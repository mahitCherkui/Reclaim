// Talks to every libreclaim socket in one directory and combines the answers.
#pragma once

#include <chrono>
#include <cstdint>
#include <map>
#include <memory>
#include <mutex>
#include <optional>
#include <string>
#include <vector>

#include "protocol.h"

namespace reclaim::agent {

// One connection to one process. Not thread safe.
class LibConnection {
 public:
  explicit LibConnection(std::string path) : path_(std::move(path)) {}
  ~LibConnection() { Close(); }
  LibConnection(const LibConnection&) = delete;
  LibConnection& operator=(const LibConnection&) = delete;

  // Sends a request and waits for `expect`. Reconnects once if the peer went away.
  // Returns nullopt on timeout, error reply or malformed data.
  template <typename T>
  std::optional<T> Call(wire::Type request, wire::Type expect, std::chrono::milliseconds timeout) {
    const auto payload = Exchange(request, expect, timeout);
    if (!payload) return std::nullopt;
    return wire::Decode<T>(*payload);
  }

 private:
  using Clock = std::chrono::steady_clock;
  std::optional<std::vector<uint8_t>> Exchange(wire::Type request, wire::Type expect,
                                               std::chrono::milliseconds timeout);
  bool Connect();
  bool ReadExact(uint8_t* out, size_t n, Clock::time_point deadline);
  void Close();

  std::string path_;
  int fd_ = -1;
};

struct CombinedStats {
  wire::Stats stats;
  uint32_t processes = 0;
};

// Thread safe. A purge does not block usage reads: they use separate connections.
class ProcessSet {
 public:
  explicit ProcessSet(std::string dir) : dir_(std::move(dir)) {}

  std::optional<wire::Usage> Usage();
  std::optional<CombinedStats> Stats();
  // Like Stats, but returns nullopt at once if a purge or another reading is running.
  std::optional<CombinedStats> TryStats();
  // Purges every process. nullopt if none could be purged.
  std::optional<wire::Purged> Purge();

 private:
  struct Pool {
    std::mutex mu;
    std::map<std::string, std::unique_ptr<LibConnection>> connections;
  };
  // Adds connections for new sockets and drops those whose socket is gone.
  void Refresh(Pool& pool) const;
  std::optional<CombinedStats> StatsLocked();

  std::string dir_;
  Pool fast_;  // usage
  Pool slow_;  // stats and purge
};

}  // namespace reclaim::agent
