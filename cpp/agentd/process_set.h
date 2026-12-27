// Talks to every libreclaim socket in one directory and combines the answers.
#pragma once

#include <chrono>
#include <cstdint>
#include <map>
#include <memory>
#include <mutex>
#include <optional>
#include <span>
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
    wire::Buffer out;
    return Parse<T>(Exchange({out.data(), wire::Encode(out, request)}, expect, timeout));
  }

  // The parts of Call, for a watch: one request, many answers.
  struct Message {
    wire::Type type{};
    std::vector<uint8_t> payload;
  };
  bool Send(std::span<const uint8_t> request);
  bool Readable(std::chrono::milliseconds timeout) const;  // also true if the peer hung up
  // Closes the connection on failure.
  std::optional<Message> Receive(std::chrono::milliseconds timeout);
  const std::string& path() const { return path_; }
  // Whether the latest request was delivered, so that somebody is there.
  bool reached() const { return reached_; }

 private:
  using Clock = std::chrono::steady_clock;
  template <typename T>
  static std::optional<T> Parse(const std::optional<std::vector<uint8_t>>& payload) {
    if (!payload) return std::nullopt;
    return wire::Decode<T>(*payload);
  }
  std::optional<std::vector<uint8_t>> Exchange(std::span<const uint8_t> request, wire::Type expect,
                                               std::chrono::milliseconds timeout);
  bool Connect();
  bool ReadExact(uint8_t* out, size_t n, Clock::time_point deadline);
  void Close();

  std::string path_;
  int fd_ = -1;
  bool reached_ = false;
};

// What a watched process pushed.
struct Reading {
  wire::Usage usage;
  bool periodic = false;             // false for a crossing
  std::optional<wire::Stats> stats;  // with periodic readings, if there is only one process
};

// Follows the usage of the container through one of its processes: all see the same cgroup. Every
// watch has its own connection, so other requests cannot hold it up. Not thread safe.
class Watcher {
 public:
  Watcher(std::string dir, const wire::Watch& watch) : dir_(std::move(dir)), watch_(watch) {}

  // Waits for the next reading; *out stays empty if none came in time. Moves on to another
  // process if this one is gone or silent. Returns false if none answers.
  bool Next(std::chrono::milliseconds timeout, std::optional<Reading>* out);
  // Looks for a crossing again after one was reported.
  void Rearm();

 private:
  using Clock = std::chrono::steady_clock;
  bool Connect(std::optional<Reading>* out);
  std::optional<Reading> Read();
  bool Subscribe();

  std::string dir_;
  wire::Watch watch_;
  std::unique_ptr<LibConnection> conn_;
  Clock::time_point overdue_{};  // when silence means trouble
};

struct CombinedStats {
  wire::Stats stats;
  uint32_t processes = 0;
};

// Thread safe.
class ProcessSet {
 public:
  explicit ProcessSet(std::string dir) : dir_(std::move(dir)) {}

  std::optional<CombinedStats> Stats();
  // Like Stats, but returns nullopt at once if a purge or another reading is running.
  std::optional<CombinedStats> TryStats();
  // Purges every process, as far as time allows. nullopt if none could be purged. *asked is how
  // many could be asked.
  std::optional<wire::Purged> Purge(size_t* asked);

 private:
  // Adds connections for new sockets and drops those whose socket is gone.
  void Refresh();
  std::optional<CombinedStats> StatsLocked();

  std::string dir_;
  std::mutex mu_;
  std::map<std::string, std::unique_ptr<LibConnection>> connections_;
};

}  // namespace reclaim::agent
