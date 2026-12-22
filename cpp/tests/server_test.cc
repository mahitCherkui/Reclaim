#include "server.h"

#include <gtest/gtest.h>
#include <sys/stat.h>
#include <sys/wait.h>

#include "process_set.h"
#include "test_util.h"

namespace reclaim {
namespace {

using namespace std::chrono_literals;
using test::FakeJemalloc;

class ServerTest : public ::testing::Test {
 protected:
  void SetUp() override {
    FakeJemalloc::Reset();
    test::WriteFakeCgroup(cgroup_);
    ASSERT_EQ(server_.Start(0), 0);
    const int fd = test::ConnectTo(path_);
    ASSERT_GE(fd, 0);
    ::close(fd);
  }
  // Sends bytes and reports whether the server hangs up.
  bool HangsUpOn(const std::string& bytes) const {
    const int fd = test::ConnectTo(path_);
    timeval tv{1, 0};
    ::setsockopt(fd, SOL_SOCKET, SO_RCVTIMEO, &tv, sizeof(tv));
    EXPECT_EQ(::send(fd, bytes.data(), bytes.size(), MSG_NOSIGNAL),
              static_cast<ssize_t>(bytes.size()));
    char c;
    const ssize_t n = ::recv(fd, &c, 1, 0);
    ::close(fd);
    return n == 0 || (n < 0 && errno == ECONNRESET);
  }

  test::TempDir cgroup_, sockets_;
  std::string path_ = sockets_.File("1.sock");
  std::string cgroup_dir_ = cgroup_.str();
  Server server_{path_.c_str(), cgroup_dir_.c_str(), Jemalloc(&FakeJemalloc::Mallctl)};
};

TEST_F(ServerTest, AnswersEveryRequestOnOneConnection) {
  agent::LibConnection c(path_);
  const auto usage = c.Call<wire::Usage>(wire::Type::kGetUsage, wire::Type::kUsage, 1s);
  ASSERT_TRUE(usage);
  EXPECT_EQ(usage->current, 1000000U);
  const auto stats = c.Call<wire::Stats>(wire::Type::kGetStats, wire::Type::kStats, 1s);
  ASSERT_TRUE(stats);
  EXPECT_EQ(stats->dirty, 131072U);
  ASSERT_TRUE(c.Call<wire::Purged>(wire::Type::kPurge, wire::Type::kPurged, 1s));
  EXPECT_EQ(FakeJemalloc::purges, 1);
}

TEST_F(ServerTest, ReportsAFailedPurgeAndKeepsTheConnection) {
  FakeJemalloc::purge_result = EAGAIN;
  agent::LibConnection c(path_);
  EXPECT_FALSE(c.Call<wire::Purged>(wire::Type::kPurge, wire::Type::kPurged, 1s));
  EXPECT_TRUE(c.Call<wire::Usage>(wire::Type::kGetUsage, wire::Type::kUsage, 1s));
}

TEST_F(ServerTest, DropsMalformedClientsAndSurvives) {
  EXPECT_TRUE(HangsUpOn("GET / HTTP/1.1\r\n\r\n"));
  EXPECT_TRUE(HangsUpOn(std::string("RCLM\x02\x01\x00\x00\x00\x00\x00\x00", 12)));  // version 2
  EXPECT_TRUE(HangsUpOn(std::string("RCLM\x01\x01\x00\x00\xff\xff\xff\xff", 12)));  // huge length
  agent::LibConnection c(path_);
  EXPECT_TRUE(c.Call<wire::Usage>(wire::Type::kGetUsage, wire::Type::kUsage, 1s));
}

TEST_F(ServerTest, HandlesARequestSplitAcrossWrites) {
  const int fd = test::ConnectTo(path_);
  wire::Buffer out;
  const size_t size = wire::Encode(out, wire::Type::kGetUsage);
  for (size_t i = 0; i < size; ++i) {
    ASSERT_EQ(::send(fd, &out[i], 1, 0), 1);
    std::this_thread::sleep_for(1ms);
  }
  wire::Buffer in;
  EXPECT_GT(::recv(fd, in.data(), in.size(), 0), 0);
  ::close(fd);
}

TEST_F(ServerTest, SocketIsNotWorldAccessible) {
  struct stat st{};
  ASSERT_EQ(::stat(path_.c_str(), &st), 0);
  EXPECT_EQ(st.st_mode & 0777, 0660U);
}

TEST_F(ServerTest, RefusesExtraClientsWithoutHurtingOthers) {
  agent::LibConnection first(path_);
  ASSERT_TRUE(first.Call<wire::Usage>(wire::Type::kGetUsage, wire::Type::kUsage, 1s));
  std::array<int, 10> extra{};
  for (int& fd : extra) fd = test::ConnectTo(path_);
  EXPECT_TRUE(first.Call<wire::Usage>(wire::Type::kGetUsage, wire::Type::kUsage, 1s));
  for (const int fd : extra) ::close(fd);
}

TEST_F(ServerTest, StopIsRepeatableAndRemovesTheSocket) {
  server_.Stop();
  server_.Stop();
  EXPECT_NE(::access(path_.c_str(), F_OK), 0);
}

TEST(ServerLifecycle, StopsWhileWaitingToBind) {
  const test::TempDir dir;
  const std::string path = dir.File("1.sock");
  Server s(path.c_str(), "/nonexistent", Jemalloc(nullptr));
  ASSERT_EQ(s.Start(60'000), 0);
  s.Stop();  // Must not wait a minute.
  EXPECT_NE(::access(path.c_str(), F_OK), 0);
}

TEST(ServerLifecycle, BindFailureIsNotFatal) {
  Server s("/no/such/dir/1.sock", "/nonexistent", Jemalloc(nullptr));
  EXPECT_EQ(s.Start(0), 0);
  s.Stop();
}

}  // namespace
}  // namespace reclaim
