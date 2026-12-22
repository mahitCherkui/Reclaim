#include "service.h"

#include <algorithm>
#include <thread>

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
  const auto now = steady_clock::now();
  if (last_purge_ != steady_clock::time_point{} &&
      now - last_purge_ < options_.min_purge_interval) {
    return {grpc::StatusCode::RESOURCE_EXHAUSTED, "purged too recently"};
  }
  const auto purged = processes_.Purge();
  if (!purged) return NoProcess();
  last_purge_ = now;
  out->set_before_bytes(purged->before);
  out->set_after_bytes(purged->after);
  out->set_duration_us(purged->duration_us);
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

  const milliseconds interval(
      std::clamp<uint32_t>(request->interval_ms() == 0 ? 50 : request->interval_ms(), 10, 1000));
  bool was_above = false;
  steady_clock::time_point last_sent{};
  while (!context->IsCancelled() && !stopping_.load()) {
    const auto usage = processes_.Usage();
    if (!usage) return NoProcess();
    const bool above =
        request->watermark_bytes() > 0 && usage->current >= request->watermark_bytes();
    const auto now = steady_clock::now();
    const bool crossed = above && !was_above;
    if (crossed || now - last_sent >= options_.heartbeat) {
      v1::PressureEvent event;
      // A crossing is urgent, so it does not wait for heap statistics.
      if (const auto heap = crossed ? std::nullopt : processes_.TryStats()) {
        event.set_has_heap(true);
        event.set_inactive_file_bytes(heap->stats.inactive_file);
        event.set_reclaimable_bytes(heap->stats.dirty + heap->stats.muzzy);
        event.set_allocated_bytes(heap->stats.allocated);
      }
      event.set_current_bytes(usage->current);
      event.set_max_bytes(usage->max);
      event.set_oom_kills(usage->oom_kills);
      event.set_above_watermark(above);
      if (!writer->Write(event)) break;
      last_sent = now;
    }
    was_above = above;
    std::this_thread::sleep_for(interval);
  }
  return grpc::Status::OK;
}

}  // namespace reclaim::agent
