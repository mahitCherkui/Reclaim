// Calls the sidecar's handlers from plain threads, with no gRPC transport. This is what
// ThreadSanitizer checks: Debian's gRPC is not instrumented, so tests that go
// through it report false races inside the library.
#include <gtest/gtest.h>

#include "server.h"
#include "service.h"
#include "test_util.h"

namespace reclaim::agent {
namespace {

using namespace std::chrono_literals;
using test::FakeJemalloc;

TEST(Concurrency, StatsPurgeAndUsageWhileAProcessRestarts) {
  FakeJemalloc::Reset();
  const test::TempDir cgroup, sockets;
  test::WriteFakeCgroup(cgroup);
  const std::string cgroup_dir = cgroup.str(), a = sockets.File("1.sock"),
                    b = sockets.File("2.sock");
  Server stable(a.c_str(), cgroup_dir.c_str(), Jemalloc(&FakeJemalloc::Mallctl));
  ASSERT_EQ(stable.Start(0), 0);
  ::close(test::ConnectTo(a));

  AgentService service({.socket_dir = sockets.str(),
                        .min_purge_interval = 0ms,
                        .heartbeat = 100ms,
                        .max_watches = 4});
  std::atomic<bool> stop{false};
  std::atomic<int> stats_ok{0}, purges_ok{0}, readings{0};
  std::vector<std::thread> threads;
  for (int t = 0; t < 3; ++t) {
    threads.emplace_back([&] {
      v1::MemoryStats s;
      while (!stop) stats_ok += service.GetStats(nullptr, nullptr, &s).ok();
    });
    threads.emplace_back([&, t] {
      for (int i = 0; !stop; ++i) {
        v1::PurgeRequest request;
        request.set_request_id(std::to_string(t) + "-" + std::to_string(i / 2));  // Each ID twice.
        v1::PurgeResult result;
        purges_ok += service.Purge(nullptr, &request, &result).ok();
      }
    });
    threads.emplace_back([&] {
      while (!stop) {
        Watcher watcher(sockets.str(), {.above = UINT64_MAX, .interval_ms = 10, .period_ms = 100});
        std::optional<Reading> reading;
        for (int i = 0; i < 3 && watcher.Next(150ms, &reading); ++i)
          readings += reading.has_value();
      }
    });
  }
  for (int i = 0; i < 20; ++i) {
    Server flapping(b.c_str(), cgroup_dir.c_str(), Jemalloc(&FakeJemalloc::Mallctl));
    ASSERT_EQ(flapping.Start(0), 0);
    std::this_thread::sleep_for(20ms);
  }
  stop = true;
  for (auto& t : threads) t.join();
  EXPECT_GT(stats_ok, 0);
  EXPECT_GT(purges_ok, 0);
  EXPECT_GT(readings, 0);
}

}  // namespace
}  // namespace reclaim::agent
