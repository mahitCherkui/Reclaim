#include "service.h"

#include <grpcpp/grpcpp.h>
#include <gtest/gtest.h>

#include "server.h"
#include "test_util.h"

namespace reclaim::agent {
namespace {

using namespace std::chrono_literals;
using test::FakeJemalloc;

// A real gRPC server over real Unix sockets; only jemalloc and the cgroup are fake.
class ServiceTest : public ::testing::Test {
 protected:
  void SetUp() override {
    FakeJemalloc::Reset();
    test::WriteFakeCgroup(cgroup_);
    grpc::ServerBuilder b;
    b.RegisterService(&service_);
    server_ = b.BuildAndStart();
    stub_ = v1::ReclaimAgent::NewStub(server_->InProcessChannel({}));
  }
  void TearDown() override {
    service_.Shutdown();
    server_->Shutdown();
  }
  void StartLib(const std::string& name) {
    paths_.push_back(sockets_.File(name));
    libs_.push_back(std::make_unique<Server>(paths_.back().c_str(), cgroup_dir_.c_str(),
                                             Jemalloc(&FakeJemalloc::Mallctl)));
    ASSERT_EQ(libs_.back()->Start(0), 0);
    ::close(test::ConnectTo(paths_.back()));
  }
  grpc::Status Purge(const std::string& id, v1::PurgeResult* out) {
    grpc::ClientContext ctx;
    v1::PurgeRequest req;
    req.set_request_id(id);
    return stub_->Purge(&ctx, req, out);
  }
  grpc::Status Stats(v1::MemoryStats* out) {
    grpc::ClientContext ctx;
    return stub_->GetStats(&ctx, {}, out);
  }

  test::TempDir cgroup_, sockets_;
  std::string cgroup_dir_ = cgroup_.str();
  std::deque<std::string> paths_;  // Stable addresses: servers keep pointers to them.
  std::vector<std::unique_ptr<Server>> libs_;
  AgentService service_{{.socket_dir = sockets_.str(),
                         .min_purge_interval = 200ms,
                         .heartbeat = 100ms,
                         .max_watches = 1}};
  std::unique_ptr<grpc::Server> server_;
  std::unique_ptr<v1::ReclaimAgent::Stub> stub_;
};

TEST_F(ServiceTest, FailsClearlyWithNoProcess) {
  v1::MemoryStats s;
  EXPECT_EQ(Stats(&s).error_code(), grpc::StatusCode::FAILED_PRECONDITION);
  v1::PurgeResult p;
  EXPECT_EQ(Purge("a", &p).error_code(), grpc::StatusCode::FAILED_PRECONDITION);
}

TEST_F(ServiceTest, SumsHeapsButNotTheSharedCgroup) {
  StartLib("1.sock");
  StartLib("2.sock");
  v1::MemoryStats s;
  ASSERT_TRUE(Stats(&s).ok());
  EXPECT_EQ(s.processes(), 2U);
  EXPECT_EQ(s.dirty_bytes(), 2U * 131072);
  EXPECT_EQ(s.current_bytes(), 1000000U);
}

TEST_F(ServiceTest, IgnoresAStaleSocketAndNoticesAnExit) {
  StartLib("1.sock");
  StartLib("2.sock");
  sockets_.Write("9.sock", "");  // Left behind by a killed process.
  v1::MemoryStats s;
  ASSERT_TRUE(Stats(&s).ok());
  EXPECT_EQ(s.processes(), 2U);
  libs_[0]->Stop();
  ASSERT_TRUE(Stats(&s).ok());
  EXPECT_EQ(s.processes(), 1U);
}

TEST_F(ServiceTest, ReconnectsAfterTheProcessRestarts) {
  StartLib("1.sock");
  v1::MemoryStats s;
  ASSERT_TRUE(Stats(&s).ok());
  libs_.clear();
  StartLib("1.sock");
  EXPECT_TRUE(Stats(&s).ok());
}

TEST_F(ServiceTest, PurgeIsIdempotentAndRateLimited) {
  StartLib("1.sock");
  v1::PurgeResult p;
  ASSERT_TRUE(Purge("a", &p).ok());
  EXPECT_FALSE(p.replayed());
  ASSERT_TRUE(Purge("a", &p).ok());
  EXPECT_TRUE(p.replayed());
  EXPECT_EQ(FakeJemalloc::purges, 1);
  EXPECT_EQ(Purge("b", &p).error_code(), grpc::StatusCode::RESOURCE_EXHAUSTED);
  std::this_thread::sleep_for(250ms);
  EXPECT_TRUE(Purge("b", &p).ok());
  EXPECT_EQ(FakeJemalloc::purges, 2);
}

TEST_F(ServiceTest, FailedPurgeIsNotRemembered) {
  StartLib("1.sock");
  FakeJemalloc::purge_result = EAGAIN;
  v1::PurgeResult p;
  EXPECT_FALSE(Purge("a", &p).ok());
  FakeJemalloc::purge_result = 0;
  // It costs as much as one that works, so it counts for the rate limit.
  EXPECT_EQ(Purge("a", &p).error_code(), grpc::StatusCode::RESOURCE_EXHAUSTED);
  std::this_thread::sleep_for(250ms);
  EXPECT_TRUE(Purge("a", &p).ok());
}

TEST_F(ServiceTest, AWorkingSetWatchLeavesOutPageCache) {
  StartLib("1.sock");
  grpc::ClientContext ctx;
  ctx.set_deadline(std::chrono::system_clock::now() + 5s);
  v1::WatchRequest req;
  req.set_watermark_bytes(1500000);
  req.set_interval_ms(10);
  req.set_working_set(true);
  cgroup_.Write("memory.stat", "inactive_file 400000\n");
  cgroup_.Write("memory.current", "1800000\n");
  const auto reader = stub_->WatchPressure(&ctx, req);
  v1::PressureEvent e;
  for (int i = 0; i < 3; ++i) {
    ASSERT_TRUE(reader->Read(&e));
    EXPECT_FALSE(e.above_watermark());
  }
  cgroup_.Write("memory.current", "2000000\n");
  while (reader->Read(&e) && !e.above_watermark()) {
  }
  EXPECT_TRUE(e.above_watermark());
  EXPECT_EQ(e.current_bytes(), 2000000U);
  EXPECT_EQ(e.inactive_file_bytes(), 400000U);
  ctx.TryCancel();
  reader->Finish();
}

TEST_F(ServiceTest, RemovesSocketsOfDeadProcesses) {
  StartLib("1.sock");
  const std::string dead = sockets_.File("2.sock"), young = sockets_.File("3.sock");
  sockets_.Write("2.sock", "");
  sockets_.Write("3.sock", "");
  std::filesystem::last_write_time(dead, std::filesystem::file_time_type::clock::now() - 1min);
  v1::MemoryStats s;
  ASSERT_TRUE(Stats(&s).ok());
  EXPECT_FALSE(std::filesystem::exists(dead));
  EXPECT_TRUE(std::filesystem::exists(young));  // It may be about to listen.
  EXPECT_EQ(s.active_file_bytes() + s.shmem_bytes() + s.kernel_bytes() + s.swap_bytes(),
            57344U + 512U);  // With socket buffers.
}

TEST_F(ServiceTest, RejectsBadRequestIds) {
  v1::PurgeResult p;
  EXPECT_EQ(Purge("", &p).error_code(), grpc::StatusCode::INVALID_ARGUMENT);
  EXPECT_EQ(Purge(std::string(65, 'x'), &p).error_code(), grpc::StatusCode::INVALID_ARGUMENT);
}

TEST_F(ServiceTest, WatchReportsACrossingAtOnceAndLimitsWatchers) {
  StartLib("1.sock");
  grpc::ClientContext ctx;
  v1::WatchRequest req;
  req.set_watermark_bytes(1500000);
  req.set_interval_ms(10);
  const auto reader = stub_->WatchPressure(&ctx, req);
  v1::PressureEvent e;
  ASSERT_TRUE(reader->Read(&e));
  EXPECT_FALSE(e.above_watermark());
  EXPECT_TRUE(e.has_heap());
  EXPECT_EQ(e.reclaimable_bytes(), 3U * 65536);
  EXPECT_GT(e.allocated_bytes(), 0U);
  EXPECT_EQ(e.inactive_file_bytes(), 4096U);

  grpc::ClientContext ctx2;
  const auto second = stub_->WatchPressure(&ctx2, req);
  v1::PressureEvent unused;
  EXPECT_FALSE(second->Read(&unused));
  EXPECT_EQ(second->Finish().error_code(), grpc::StatusCode::RESOURCE_EXHAUSTED);

  cgroup_.Write("memory.current", "1600000\n");
  while (reader->Read(&e) && !e.above_watermark()) {
  }
  EXPECT_TRUE(e.above_watermark());
  EXPECT_EQ(e.current_bytes(), 1600000U);
  ctx.TryCancel();
  reader->Finish();
}

// The operator replaces its watch after every growth, and slots are few.
TEST_F(ServiceTest, AWatchCancelledAfterACrossingFreesItsSlotLongBeforeTheHeartbeat) {
  StartLib("1.sock");
  AgentService slow{{.socket_dir = sockets_.str(), .heartbeat = 5s, .max_watches = 1}};
  grpc::ServerBuilder b;
  b.RegisterService(&slow);
  const auto server = b.BuildAndStart();
  const auto stub = v1::ReclaimAgent::NewStub(server->InProcessChannel({}));
  v1::WatchRequest req;
  req.set_watermark_bytes(1);  // Crossed from the start.
  v1::PressureEvent e;
  for (int growth = 0; growth < 3; ++growth) {
    bool started = false;
    for (int i = 0; i < 20 && !started; ++i) {  // 1 s: far less than the heartbeat.
      grpc::ClientContext ctx;
      const auto reader = stub->WatchPressure(&ctx, req);
      started = reader->Read(&e);
      ctx.TryCancel();
      reader->Finish();
      if (!started) std::this_thread::sleep_for(50ms);
    }
    EXPECT_TRUE(started) << "growth " << growth;
  }
  slow.Shutdown();
  server->Shutdown();
}

TEST_F(ServiceTest, WatchEndsWhenTheSocketDisappears) {
  StartLib("1.sock");
  grpc::ClientContext ctx;
  ctx.set_deadline(std::chrono::system_clock::now() + 3s);
  const auto reader = stub_->WatchPressure(&ctx, {});
  v1::PressureEvent e;
  ASSERT_TRUE(reader->Read(&e));
  std::filesystem::rename(paths_[0], sockets_.File("1.sock.gone"));  // The process lives on.
  while (reader->Read(&e)) {
  }
  EXPECT_EQ(reader->Finish().error_code(), grpc::StatusCode::FAILED_PRECONDITION);
}

TEST_F(ServiceTest, WatchLooksForACrossingAgainOnceUsageHasFallen) {
  StartLib("1.sock");
  grpc::ClientContext ctx;
  ctx.set_deadline(std::chrono::system_clock::now() + 10s);
  v1::WatchRequest req;
  req.set_watermark_bytes(1500000);
  req.set_interval_ms(10);
  const auto reader = stub_->WatchPressure(&ctx, req);
  v1::PressureEvent e;
  const auto next_crossing = [&] {  // Crossings come without heap statistics, heartbeats with.
    while (reader->Read(&e)) {
      if (e.above_watermark() && !e.has_heap()) return true;
    }
    return false;
  };
  for (int burst = 0; burst < 2; ++burst) {
    cgroup_.Write("memory.current", "1600000\n");
    ASSERT_TRUE(next_crossing()) << "burst " << burst;
    cgroup_.Write("memory.current", "1000000\n");
    while (reader->Read(&e) && e.above_watermark()) {
    }
  }
  ctx.TryCancel();
  reader->Finish();
}

TEST_F(ServiceTest, WatchSumsTheHeapsOfAllProcesses) {
  StartLib("1.sock");
  StartLib("2.sock");
  grpc::ClientContext ctx;
  const auto reader = stub_->WatchPressure(&ctx, {});
  v1::PressureEvent e;
  ASSERT_TRUE(reader->Read(&e));
  EXPECT_EQ(e.current_bytes(), 1000000U);
  EXPECT_EQ(e.reclaimable_bytes(), 2U * 3 * 65536);
  ctx.TryCancel();
  reader->Finish();
}

TEST_F(ServiceTest, WatchMovesToAnotherProcess) {
  StartLib("1.sock");
  StartLib("2.sock");
  grpc::ClientContext ctx;
  ctx.set_deadline(std::chrono::system_clock::now() + 5s);
  const auto reader = stub_->WatchPressure(&ctx, {});
  v1::PressureEvent e;
  ASSERT_TRUE(reader->Read(&e));
  libs_[0]->Stop();
  for (int i = 0; i < 5; ++i) ASSERT_TRUE(reader->Read(&e)) << i;
  EXPECT_EQ(e.reclaimable_bytes(), 3U * 65536);
  ctx.TryCancel();
  reader->Finish();
}

TEST_F(ServiceTest, WatchEndsWhenTheProcessDies) {
  StartLib("1.sock");
  grpc::ClientContext ctx;
  const auto reader = stub_->WatchPressure(&ctx, {});
  v1::PressureEvent e;
  ASSERT_TRUE(reader->Read(&e));
  libs_.clear();
  while (reader->Read(&e)) {
  }
  EXPECT_EQ(reader->Finish().error_code(), grpc::StatusCode::FAILED_PRECONDITION);
}

}  // namespace
}  // namespace reclaim::agent
