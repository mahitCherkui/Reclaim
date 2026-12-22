#include "burst.h"

#include <algorithm>
#include <array>
#include <barrier>
#include <chrono>
#include <condition_variable>
#include <cstring>
#include <random>
#include <thread>

namespace burstd {
namespace {

constexpr size_t kPage = 4096;
constexpr size_t kLiveChunk = 256 * 1024;

// Writes one byte per page so the kernel has to back the whole range.
void Touch(char* p, size_t n, char v) {
  for (size_t i = 0; i < n; i += kPage) static_cast<volatile char*>(p)[i] = v;
  static_cast<volatile char*>(p)[n - 1] = v;
}

// Mixed sizes: mostly small objects by count, mostly large ones by bytes.
size_t NextSize(std::minstd_rand& rng) {
  static constexpr std::array<size_t, 10> kSizes = {64,    256,   1024,   4096,   8192,
                                                    16384, 65536, 131072, 262144, 1048576};
  return kSizes[rng() % kSizes.size()];
}

}  // namespace

struct WorkerPool::Impl {
  std::mutex mu;
  std::condition_variable start, done;
  const std::function<void(size_t)>* fn = nullptr;
  uint64_t generation = 0;
  size_t pending = 0;
  bool stop = false;
  std::vector<std::thread> threads;

  void Loop(size_t index) {
    uint64_t seen = 0;
    std::unique_lock lock(mu);
    for (;;) {
      start.wait(lock, [&] { return stop || generation != seen; });
      if (stop) return;
      seen = generation;
      const auto* task = fn;
      lock.unlock();
      (*task)(index);
      lock.lock();
      if (--pending == 0) done.notify_all();
    }
  }
};

WorkerPool::WorkerPool(size_t threads) : impl_(std::make_unique<Impl>()) {
  for (size_t i = 0; i < threads; ++i) {
    impl_->threads.emplace_back([this, i] { impl_->Loop(i); });
  }
}

WorkerPool::~WorkerPool() {
  {
    const std::scoped_lock lock(impl_->mu);
    impl_->stop = true;
  }
  impl_->start.notify_all();
  for (auto& t : impl_->threads) t.join();
}

size_t WorkerPool::size() const { return impl_->threads.size(); }

void WorkerPool::RunOnAll(const std::function<void(size_t)>& fn) {
  std::unique_lock lock(impl_->mu);
  impl_->fn = &fn;
  impl_->pending = impl_->threads.size();
  ++impl_->generation;
  impl_->start.notify_all();
  impl_->done.wait(lock, [&] { return impl_->pending == 0; });
}

void Workload::Burst(uint64_t bytes, uint64_t hold_ms, uint64_t ramp_ms) {
  const std::scoped_lock lock(mu_);
  const uint64_t share = bytes / pool_.size();
  // All threads finish allocating before the hold starts, so the peak is real.
  std::barrier all_allocated(static_cast<std::ptrdiff_t>(pool_.size()));
  const auto start = std::chrono::steady_clock::now();
  pool_.RunOnAll([&](size_t index) {
    std::minstd_rand rng(static_cast<unsigned>(index + 1));  // Same sizes every run.
    std::vector<std::unique_ptr<char[]>> blocks;
    uint64_t total = 0;
    while (total < share) {
      const size_t n = NextSize(rng);
      blocks.emplace_back(new char[n]);
      Touch(blocks.back().get(), n, static_cast<char>(index));
      total += n;
      if (ramp_ms > 0) {  // Pace allocation so the burst grows linearly over ramp_ms.
        std::this_thread::sleep_until(
            start + std::chrono::microseconds(ramp_ms * 1000 * std::min(total, share) / share));
      }
    }
    all_allocated.arrive_and_wait();
    std::this_thread::sleep_for(std::chrono::milliseconds(hold_ms));
    blocks.clear();
  });
}

void Workload::SetLive(uint64_t bytes) {
  const std::scoped_lock lock(mu_);
  const size_t chunks = static_cast<size_t>(bytes / kLiveChunk);
  while (live_.size() > chunks) live_.pop_back();
  while (live_.size() < chunks) {
    live_.emplace_back(new char[kLiveChunk]);
    Touch(live_.back().get(), kLiveChunk, 1);
  }
}

void Workload::Fragment(uint64_t bytes) {
  const std::scoped_lock lock(mu_);
  std::minstd_rand rng(1);
  fragments_.clear();
  for (uint64_t total = 0; total < bytes;) {
    const size_t n = size_t{256} << (rng() % 5);
    fragments_.emplace_back(new char[n]);
    Touch(fragments_.back().get(), n, 1);
    total += n;
  }
  std::erase_if(fragments_, [&](const auto&) { return rng() % 4 != 0; });
}

uint64_t Workload::Work() {
  static constexpr std::array<size_t, 6> kSizes = {4096, 16384, 65536, 131072, 262144, 524288};
  std::array<std::unique_ptr<char[]>, kSizes.size()> buffers;
  uint64_t hash = 14695981039346656037ULL;
  for (size_t i = 0; i < kSizes.size(); ++i) {
    buffers[i].reset(new char[kSizes[i]]);
    std::memset(buffers[i].get(), static_cast<int>(i + 1), kSizes[i]);
    for (size_t j = 0; j < kSizes[i]; j += 64) {
      hash = (hash ^ static_cast<unsigned char>(buffers[i][j])) * 1099511628211ULL;
    }
  }
  return hash;
}

}  // namespace burstd
