#pragma once

#include <atomic>
#include <chrono>
#include <deque>
#include <mutex>
#include <string>
#include <utility>

#include "process_set.h"
#include "reclaim/v1/agent.grpc.pb.h"

namespace reclaim::agent {

struct ServiceOptions {
  std::string socket_dir = "/run/reclaim";
  std::chrono::milliseconds min_purge_interval{5000};
  std::chrono::milliseconds heartbeat{1000};
  int max_watches = 4;
  // Common name the client certificate must carry. Every agent's certificate is signed by the
  // same CA as the operator's, so a valid certificate alone does not prove who is calling.
  // Empty accepts any caller.
  std::string required_client{};
};

class AgentService final : public v1::ReclaimAgent::Service {
 public:
  explicit AgentService(ServiceOptions options)
      : options_(std::move(options)), processes_(options_.socket_dir) {}

  // Ends open watches so the server can shut down.
  void Shutdown() { stopping_.store(true); }

  grpc::Status GetStats(grpc::ServerContext*, const v1::GetStatsRequest*,
                        v1::MemoryStats*) override;
  grpc::Status Purge(grpc::ServerContext*, const v1::PurgeRequest*, v1::PurgeResult*) override;
  grpc::Status WatchPressure(grpc::ServerContext*, const v1::WatchRequest*,
                             grpc::ServerWriter<v1::PressureEvent>*) override;

 private:
  static constexpr size_t kRememberedPurges = 64;
  grpc::Status Authorize(const grpc::ServerContext* context) const;

  ServiceOptions options_;
  ProcessSet processes_;
  std::atomic<bool> stopping_{false};
  std::atomic<int> watches_{0};

  std::mutex purge_mu_;  // Also serializes purges, so a retry waits for the original.
  std::deque<std::pair<std::string, v1::PurgeResult>> recent_;
  std::chrono::steady_clock::time_point last_purge_{};
};

}  // namespace reclaim::agent
