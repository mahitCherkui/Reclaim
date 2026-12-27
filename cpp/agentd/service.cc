#include "service.h"

#include <algorithm>

namespace reclaim::agent {
namespace {

using std::chrono::milliseconds;
using std::chrono::steady_clock;

grpc::Status NoProcess() {
  return {
      grpc::StatusCode::FAILED_PRECONDITION,
      "no process with jemalloc is connected; check LD_PRELOAD and the shared socket directory"};
}

}  // namespace

grpc::Status AgentService::Authorize(const grpc::ServerContext* context) const {
  if (options_.required_client.empty()) return grpc::Status::OK;
  const auto auth = context->auth_context();
  if (auth && auth->IsPeerAuthenticated()) {
    for (const grpc::string_ref& name : auth->FindPropertyValues("x509_common_name")) {
      if (name == options_.required_client) return grpc::Status::OK;
    }
  }
  return {grpc::StatusCode::PERMISSION_DENIED, "caller is not " + options_.required_client};
}

grpc::Status AgentService::GetStats(grpc::ServerContext* context, const v1::GetStatsRequest*,
                                    v1::MemoryStats* out) {
  if (auto denied = Authorize(context); !denied.ok()) return denied;
  const auto combined = processes_.Stats();
  if (!combined) return NoProcess();
  const wire::Stats& s = combined->stats;
  out->set_current_bytes(s.current);
  out->set_max_bytes(s.max);
  out->set_anon_bytes(s.anon);
  out->set_inactive_file_bytes(s.inactive_file);
  out->set_oom_kills(s.oom_kills);
  out->set_psi_some_avg10_centi(s.psi_avg10_centi);
  out->set_psi_some_total_us(s.psi_total_us);
  out->set_allocated_bytes(s.allocated);
  out->set_active_bytes(s.active);
  out->set_resident_bytes(s.resident);
  out->set_dirty_bytes(s.dirty);
  out->set_muzzy_bytes(s.muzzy);
  out->set_processes(combined->processes);
  out->set_active_file_bytes(s.active_file);
  out->set_shmem_bytes(s.shmem);
  out->set_kernel_bytes(s.kernel);
  out->set_swap_bytes(s.swap);
  return grpc::Status::OK;
}

grpc::Status AgentService::Purge(grpc::ServerContext* context, const v1::PurgeRequest* request,
                                 v1::PurgeResult* out) {
  if (auto denied = Authorize(context); !denied.ok()) return denied;
  const std::string& id = request->request_id();
  if (id.empty() || id.size() > 64) {
    return {grpc::StatusCode::INVALID_ARGUMENT, "request_id must be 1 to 64 characters"};
  }
  const std::scoped_lock lock(purge_mu_);
  const auto seen =
      std::find_if(recent_.begin(), recent_.end(), [&](const auto& r) { return r.first == id; });
  if (seen != recent_.end()) {
    *out = seen->second;
    out->set_replayed(true);
    return grpc::Status::OK;
  }
  if (last_purge_ != steady_clock::time_point{} &&
      steady_clock::now() - last_purge_ < options_.min_purge_interval) {
    return {grpc::StatusCode::RESOURCE_EXHAUSTED, "purged too recently"};
  }
  size_t asked = 0;
  const auto purged = processes_.Purge(&asked);
  last_purge_ =
      steady_clock::now();  // Of every attempt: a purge that failed or was slow costs as well.
  if (!purged && asked > 0) {
    return {grpc::StatusCode::ABORTED,
            "the purge failed, took too long, or an earlier one is still running"};
  }
  if (!purged) return NoProcess();
  out->set_before_bytes(purged->before);
  out->set_after_bytes(purged->after);
  out->set_duration_us(purged->duration_us);
  out->set_cost_cpu_us(purged->cost_us);
  out->set_service_cpu_us(purged->cpu_us);
  out->set_service_elapsed_us(purged->elapsed_us);
  recent_.emplace_back(id, *out);
  if (recent_.size() > kRememberedPurges) recent_.pop_front();
  return grpc::Status::OK;
}

grpc::Status AgentService::WatchPressure(grpc::ServerContext* context,
                                         const v1::WatchRequest* request,
                                         grpc::ServerWriter<v1::PressureEvent>* writer) {
  if (auto denied = Authorize(context); !denied.ok()) return denied;
  // Each watch holds a server thread, so their number is bounded.
  struct Slot {
    std::atomic<int>& count;
    const bool ok;
    Slot(std::atomic<int>& c, int max) : count(c), ok(c.fetch_add(1) < max) {}
    ~Slot() { count.fetch_sub(1); }
  } slot(watches_, options_.max_watches);
  if (!slot.ok) return {grpc::StatusCode::RESOURCE_EXHAUSTED, "too many watches"};

  const uint64_t watermark = request->watermark_bytes();
  const uint32_t interval =
      std::clamp<uint32_t>(request->interval_ms() == 0 ? 50 : request->interval_ms(), 10, 1000);
  // The library's own thread looks and reports. Nearly all the cost of watching is waking threads
  // up, so nothing here asks for a reading: that would wake both sides once more each time.
  Watcher watcher(options_.socket_dir,
                  {.above = watermark > 0 ? watermark : UINT64_MAX,
                   .interval_ms = interval,
                   .period_ms = static_cast<uint64_t>(options_.heartbeat.count()),
                   .working_set = request->working_set() ? 1U : 0U});
  // A cancelled watch is only noticed between readings. The operator starts a new one after every
  // growth, and a growth follows a crossing, so only then is it worth waking up to look.
  constexpr milliseconds kCancelCheck{250};
  bool was_above = false;
  while (!context->IsCancelled() && !stopping_.load()) {
    std::optional<Reading> reading;
    if (!watcher.Next(was_above ? kCancelCheck : 2 * options_.heartbeat, &reading)) {
      return NoProcess();
    }
    if (!reading) continue;
    const wire::Usage& usage = reading->usage;
    const bool above = watermark > 0 && (request->working_set() ? wire::WorkingSet(usage)
                                                                : usage.current) >= watermark;
    v1::PressureEvent event;
    // A crossing is urgent, so it comes without heap statistics.
    std::optional<wire::Stats> heap = reading->stats;
    if (reading->periodic && !heap) {
      if (const auto all = processes_.TryStats()) heap = all->stats;
    }
    if (heap) {
      event.set_has_heap(true);
      event.set_reclaimable_bytes(heap->dirty + heap->muzzy);
      event.set_allocated_bytes(heap->allocated);
      event.set_active_bytes(heap->active);
      event.set_active_file_bytes(heap->active_file);
      event.set_shmem_bytes(heap->shmem);
      event.set_kernel_bytes(heap->kernel);
      event.set_swap_bytes(heap->swap);
    }
    event.set_inactive_file_bytes(usage.inactive_file);
    event.set_current_bytes(usage.current);
    event.set_max_bytes(usage.max);
    event.set_oom_kills(usage.oom_kills);
    event.set_above_watermark(above);
    if (!writer->Write(event)) break;
    if (was_above && !above) watcher.Rearm();
    was_above = above;
  }
  return grpc::Status::OK;
}

}  // namespace reclaim::agent
