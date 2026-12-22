// Memory workloads: bursts that are allocated, held and freed, plus a live heap.
#pragma once

#include <cstddef>
#include <cstdint>
#include <functional>
#include <memory>
#include <mutex>
#include <vector>

namespace burstd {

// A set of long-lived threads. They are kept between bursts, as a real server's
// worker pool would be, so jemalloc's per-thread caches and arenas persist too.
class WorkerPool {
 public:
  explicit WorkerPool(size_t threads);
  ~WorkerPool();
  WorkerPool(const WorkerPool&) = delete;
  WorkerPool& operator=(const WorkerPool&) = delete;

  size_t size() const;
  // Runs fn(i) once on every worker and waits for all of them.
  void RunOnAll(const std::function<void(size_t)>& fn);

 private:
  struct Impl;
  std::unique_ptr<Impl> impl_;
};

class Workload {
 public:
  explicit Workload(size_t threads) : pool_(threads) {}

  // Allocates `bytes` in mixed sizes across the pool, touches every page, holds
  // for `hold_ms`, then frees everything. Allocation is spread over `ramp_ms`; 0 means
  // as fast as possible. Bursts are serialized.
  void Burst(uint64_t bytes, uint64_t hold_ms, uint64_t ramp_ms);

  // Grows or shrinks the permanently held heap to `bytes`.
  void SetLive(uint64_t bytes);

  // Allocates `bytes` in small objects and frees three quarters of them at random. The rest
  // stay until the next call and pin partly empty pages that no purge can return.
  void Fragment(uint64_t bytes);

  // A small fixed request: allocates, fills and hashes ~1 MiB of buffers.
  static uint64_t Work();

 private:
  std::mutex mu_;
  WorkerPool pool_;
  std::vector<std::unique_ptr<char[]>> live_;
  std::vector<std::unique_ptr<char[]>> fragments_;
};

}  // namespace burstd
