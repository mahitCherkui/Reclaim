#include "server.h"

#include <fcntl.h>
#include <gtest/gtest.h>
#include <poll.h>
#include <sys/resource.h>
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

void Watch(agent::LibConnection& c, const wire::Watch& watch) {
  wire::Buffer out;
  ASSERT_TRUE(c.Send({out.data(), wire::Encode(out, wire::Type::kWatch, watch)}));
}

TEST_F(ServerTest, AWatchReportsAtOnceAndThenEveryPeriod) {
  agent::LibConnection c(path_);
  const auto start = std::chrono::steady_clock::now();
  Watch(c, {.above = UINT64_MAX, .interval_ms = 10, .period_ms = 150});
  for (int i = 0; i < 3; ++i) {
    const auto m = c.Receive(1s);
    ASSERT_TRUE(m);
    ASSERT_EQ(m->type, wire::Type::kStats);
    const auto s = wire::Decode<wire::Stats>(m->payload);
    EXPECT_EQ(s.current, 1000000U);
    EXPECT_EQ(s.dirty, 131072U);
    EXPECT_GE(std::chrono::steady_clock::now() - start, i * 150ms);
  }
  EXPECT_LT(std::chrono::steady_clock::now() - start, 900ms);
}

TEST_F(ServerTest, AWatchReportsOneCrossingUntilItIsAskedAgain) {
  agent::LibConnection c(path_);
  const wire::Watch watch{.above = 2000000, .interval_ms = 10, .period_ms = 10000};
  Watch(c, watch);
  ASSERT_EQ(c.Receive(1s).value().type, wire::Type::kStats);
  EXPECT_FALSE(c.Readable(50ms));
  cgroup_.Write("memory.current", "3000000");
  const auto high = c.Receive(1s);  // Long before the period ends.
  ASSERT_TRUE(high);
  ASSERT_EQ(high->type, wire::Type::kUsage);
  EXPECT_EQ(wire::Decode<wire::Usage>(high->payload).current, 3000000U);
  EXPECT_FALSE(c.Readable(100ms));
  Watch(c, watch);
  ASSERT_EQ(c.Receive(1s).value().type, wire::Type::kUsage);
}

TEST_F(ServerTest, AWatchBlocksNobodyAndANewRequestEndsIt) {
  agent::LibConnection watching(path_), other(path_);
  Watch(watching, {.above = UINT64_MAX, .interval_ms = 10, .period_ms = 100});
  ASSERT_TRUE(watching.Receive(1s));
  EXPECT_TRUE(other.Call<wire::Purged>(wire::Type::kPurge, wire::Type::kPurged, 1s));
  ASSERT_TRUE(watching.Receive(1s));
  wire::Buffer out;
  ASSERT_TRUE(watching.Send({out.data(), wire::Encode(out, wire::Type::kGetUsage)}));
  while (watching.Receive(1s).value().type != wire::Type::kUsage) {
  }
  EXPECT_FALSE(watching.Readable(300ms));
}

TEST_F(ServerTest, DropsAWatcherThatDoesNotRead) {
  const int fd = test::ConnectTo(path_);
  const int size = 1;  // The kernel raises this to its minimum, a few KiB.
  ::setsockopt(fd, SOL_SOCKET, SO_RCVBUF, &size, sizeof(size));
  wire::Buffer out;
  // Every request is answered at once; nobody reads the answers.
  const size_t n = wire::Encode(out, wire::Type::kWatch, wire::Watch{UINT64_MAX, 10, 100});
  bool dropped = false;
  for (int i = 0; i < 100'000 && !dropped; ++i) {
    dropped = ::send(fd, out.data(), n, MSG_NOSIGNAL) < 0;
  }
  EXPECT_TRUE(dropped);
  ::close(fd);
  agent::LibConnection c(path_);
  EXPECT_TRUE(c.Call<wire::Usage>(wire::Type::kGetUsage, wire::Type::kUsage, 1s));
}

TEST_F(ServerTest, StopsWhileAClientWatches) {
  agent::LibConnection c(path_);
  Watch(c, {.above = UINT64_MAX, .interval_ms = 1000, .period_ms = 10000});
  ASSERT_TRUE(c.Receive(1s));
  const auto start = std::chrono::steady_clock::now();
  server_.Stop();
  EXPECT_LT(std::chrono::steady_clock::now() - start, 1s);
  EXPECT_FALSE(c.Receive(1s));
}

TEST_F(ServerTest, APurgeReportsWhatItCosts) {
  agent::LibConnection c(path_);
  const auto idle = c.Call<wire::Purged>(wire::Type::kPurge, wire::Type::kPurged, 1s);
  ASSERT_TRUE(idle);
  EXPECT_LT(idle->cost_us, 10'000U);  // Usage did not fall, so there is nothing to fault in again.
  FakeJemalloc::on_purge = [this] { cgroup_.Write("memory.current", "1000000\n"); };
  cgroup_.Write("memory.current", "1074741824\n");  // 1 GiB more
  volatile uint64_t spin = 0;
  const auto until = std::chrono::steady_clock::now() + 100ms;
  while (std::chrono::steady_clock::now() < until) spin = spin + 1;
  const auto big = c.Call<wire::Purged>(wire::Type::kPurge, wire::Type::kPurged, 1s);
  ASSERT_TRUE(big);
  // 262,144 faults. No machine does one in under 0.04 us.
  EXPECT_GT(big->cost_us, 10'000U);
  EXPECT_GE(big->elapsed_us, 100'000U);
  EXPECT_GT(big->cpu_us, 1000U);
  EXPECT_LT(big->elapsed_us, 60'000'000U);  // since the last purge, not since boot
}

TEST_F(ServerTest, ReportsAFailedPurgeAndKeepsTheConnection) {
  FakeJemalloc::purge_result = EAGAIN;
  agent::LibConnection c(path_);
  EXPECT_FALSE(c.Call<wire::Purged>(wire::Type::kPurge, wire::Type::kPurged, 1s));
  EXPECT_TRUE(c.Call<wire::Usage>(wire::Type::kGetUsage, wire::Type::kUsage, 1s));
}

// The reason for the second thread: a burst during a long purge must not go unnoticed.
TEST_F(ServerTest, ReportsACrossingDuringAPurge) {
  std::atomic<bool> release{false};
  FakeJemalloc::on_purge = [&] {
    while (!release) std::this_thread::sleep_for(1ms);
  };
  agent::LibConnection watching(path_), purging(path_), other(path_);
  Watch(watching, {.above = 2000000, .interval_ms = 10, .period_ms = 100});
  ASSERT_EQ(watching.Receive(1s).value().type, wire::Type::kStats);
  wire::Buffer out;
  ASSERT_TRUE(purging.Send({out.data(), wire::Encode(out, wire::Type::kPurge)}));
  while (FakeJemalloc::purges == 0) std::this_thread::sleep_for(1ms);
  EXPECT_FALSE(other.Call<wire::Purged>(wire::Type::kPurge, wire::Type::kPurged, 1s));
  EXPECT_FALSE(other.Call<wire::Stats>(wire::Type::kGetStats, wire::Type::kStats, 1s));
  cgroup_.Write("memory.current", "3000000\n");
  bool crossed = false;
  for (int i = 0; i < 20 && !crossed; ++i) {
    const auto m = watching.Receive(1s);
    ASSERT_TRUE(m);
    crossed =
        m->type == wire::Type::kUsage && wire::Decode<wire::Usage>(m->payload).current == 3000000U;
  }
  EXPECT_TRUE(crossed);
  EXPECT_FALSE(purging.Readable(0ms));
  release = true;
  EXPECT_EQ(purging.Receive(1s).value().type, wire::Type::kPurged);
  EXPECT_TRUE(other.Call<wire::Stats>(wire::Type::kGetStats, wire::Type::kStats, 1s));
  EXPECT_EQ(FakeJemalloc::purges, 1);
}

TEST_F(ServerTest, StopsAndDropsClientsDuringAPurge) {
  FakeJemalloc::on_purge = [] { std::this_thread::sleep_for(200ms); };
  {
    agent::LibConnection gone(path_);
    wire::Buffer out;
    ASSERT_TRUE(gone.Send({out.data(), wire::Encode(out, wire::Type::kPurge)}));
    while (FakeJemalloc::purges == 0) std::this_thread::sleep_for(1ms);
  }
  agent::LibConnection c(path_);
  EXPECT_TRUE(c.Call<wire::Usage>(wire::Type::kGetUsage, wire::Type::kUsage, 1s));
  server_.Stop();
  EXPECT_NE(::access(path_.c_str(), F_OK), 0);
}

TEST_F(ServerTest, AnswersWhatWasAskedDuringAPurge) {
  FakeJemalloc::on_purge = [] { std::this_thread::sleep_for(50ms); };
  agent::LibConnection c(path_);
  wire::Buffer out;
  std::vector<uint8_t> both;
  for (const auto type : {wire::Type::kPurge, wire::Type::kGetUsage}) {
    const size_t n = wire::Encode(out, type);
    both.insert(both.end(), out.data(), out.data() + n);
  }
  ASSERT_TRUE(c.Send(both));
  EXPECT_EQ(c.Receive(1s).value().type, wire::Type::kPurged);
  EXPECT_EQ(c.Receive(1s).value().type, wire::Type::kUsage);
}

// A child forked in the middle of a purge would inherit an arena that jemalloc never purges again.
TEST_F(ServerTest, AForkWaitsForAPurgeAndHoldsOffTheNext) {
  std::atomic<bool> purging{false};
  FakeJemalloc::on_purge = [&] {
    purging = true;
    std::this_thread::sleep_for(100ms);
    purging = false;
  };
  agent::LibConnection c(path_);
  wire::Buffer out;
  const std::span<const uint8_t> purge{out.data(), wire::Encode(out, wire::Type::kPurge)};
  ASSERT_TRUE(c.Send(purge));
  while (!purging) std::this_thread::sleep_for(1ms);
  server_.BeforeFork();
  EXPECT_FALSE(purging);
  EXPECT_EQ(c.Receive(1s).value().type, wire::Type::kPurged);
  ASSERT_TRUE(c.Send(purge));
  std::this_thread::sleep_for(100ms);
  EXPECT_EQ(FakeJemalloc::purges, 1);
  server_.AfterFork();
  EXPECT_EQ(c.Receive(1s).value().type, wire::Type::kPurged);
  EXPECT_EQ(FakeJemalloc::purges, 2);
}

TEST_F(ServerTest, AFailureToReadUsageIsNoReading) {
  agent::LibConnection c(path_);
  ASSERT_TRUE(c.Call<wire::Usage>(wire::Type::kGetUsage, wire::Type::kUsage, 1s));
  cgroup_.Write("memory.current", "");
  EXPECT_FALSE(c.Call<wire::Purged>(wire::Type::kPurge, wire::Type::kPurged, 1s));
  EXPECT_TRUE(c.Call<wire::Usage>(wire::Type::kGetUsage, wire::Type::kUsage, 1s));
}

// What a daemon does when it starts: close everything, then open files of its own, which get the
// numbers the library was using.
TEST_F(ServerTest, SurvivesAHostThatClosesItsDescriptors) {
  const int client = test::ConnectTo(path_);
  ASSERT_GE(client, 0);
  // Once it answers, the server has accepted the connection.
  wire::Buffer out;
  const auto size = static_cast<ssize_t>(wire::Encode(out, wire::Type::kGetUsage));
  ASSERT_EQ(::send(client, out.data(), static_cast<size_t>(size), 0), size);
  pollfd answer{client, POLLIN, 0};
  ASSERT_EQ(::poll(&answer, 1, 1000), 1);
  ASSERT_GT(::recv(client, out.data(), out.size(), 0), 0);
  std::vector<int> ours;
  for (const auto& e : std::filesystem::directory_iterator("/proc/self/fd")) {
    std::error_code ec;
    const std::string to = std::filesystem::read_symlink(e.path(), ec).string();
    if (to.starts_with("socket:") || to.starts_with("pipe:") || to == cgroup_dir_) {
      if (const int fd = std::stoi(e.path().filename()); fd > 2 && fd != client) {
        ours.push_back(fd);
      }
    }
  }
  ASSERT_GE(ours.size(), 5U);
  sockets_.Write("host", std::string(100, 'h'));
  // The client stays connected. If it hung up, the server would rightly close its end and free a
  // number in the middle of this loop, which the next open() could then get.
  const int file = ::open(sockets_.File("host").c_str(), O_RDWR);
  ASSERT_GE(file, 0);
  for (const int fd : ours) ::dup2(file, fd);  // Closes and reuses the number in one step.
  // It notices at its next wakeup. Nothing is left that could wake it, except these files, which
  // are always readable.
  const int fd = test::ConnectTo(path_);
  ASSERT_GE(fd, 0);
  ::close(fd);
  agent::LibConnection after(path_);
  bool answered = false;
  for (int i = 0; i < 30 && !answered; ++i) {
    const auto usage = after.Call<wire::Usage>(wire::Type::kGetUsage, wire::Type::kUsage, 1s);
    answered = usage && usage->current == 1000000U;
    if (!answered) std::this_thread::sleep_for(100ms);
  }
  EXPECT_TRUE(answered);
  server_.Stop();
  ::close(client);
  ::close(file);
  for (const int n : ours) {
    char text[4] = {};
    EXPECT_EQ(::pread(n, text, 3, 0), 3) << "the library closed the host's descriptor " << n;
    EXPECT_STREQ(text, "hhh");
    ::close(n);
  }
  std::ifstream host(sockets_.File("host"));
  std::string content;
  std::getline(host, content);
  EXPECT_EQ(content, std::string(100, 'h'));  // Nor did it write to one.
}

TEST_F(ServerTest, WaitsQuietlyWhenDescriptorsRunOut) {
  rlimit old{};
  ::getrlimit(RLIMIT_NOFILE, &old);
  const int spare = ::socket(AF_UNIX, SOCK_STREAM | SOCK_CLOEXEC, 0);
  std::vector<int> hog;
  const rlimit low{64, old.rlim_max};
  ::setrlimit(RLIMIT_NOFILE, &low);
  for (int fd; (fd = ::dup(0)) >= 0;) hog.push_back(fd);
  sockaddr_un addr{};
  addr.sun_family = AF_UNIX;
  std::strncpy(addr.sun_path, path_.c_str(), sizeof(addr.sun_path) - 1);
  ASSERT_EQ(::connect(spare, reinterpret_cast<sockaddr*>(&addr), sizeof(addr)), 0);
  const auto cpu = [] {
    timespec t{};
    ::clock_gettime(CLOCK_PROCESS_CPUTIME_ID, &t);
    return static_cast<double>(t.tv_sec) + static_cast<double>(t.tv_nsec) / 1e9;
  };
  const double start = cpu();
  std::this_thread::sleep_for(500ms);
  EXPECT_LT(cpu() - start, 0.1);
  for (const int fd : hog) ::close(fd);
  ::setrlimit(RLIMIT_NOFILE, &old);
  ::close(spare);
  agent::LibConnection c(path_);
  EXPECT_TRUE(c.Call<wire::Usage>(wire::Type::kGetUsage, wire::Type::kUsage, 3s));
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
  timeval tv{0, 300'000};
  int refused = 0;
  for (const int fd : extra) {
    ::setsockopt(fd, SOL_SOCKET, SO_RCVTIMEO, &tv, sizeof(tv));
    char c;
    refused += ::recv(fd, &c, 1, 0) == 0 ? 1 : 0;
  }
  EXPECT_EQ(refused, 3);  // Eight at most, and one is `first`.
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

// A forked child waits before it binds, and closing all descriptors is the first thing many do.
TEST(ServerLifecycle, StartsThoughTheHostClosesThePipeFirst) {
  const test::TempDir dir;
  const std::string path = dir.File("1.sock");
  std::set<int> before;
  const auto open_fds = [] {
    std::set<int> fds;
    for (const auto& e : std::filesystem::directory_iterator("/proc/self/fd")) {
      fds.insert(std::stoi(e.path().filename()));
    }
    return fds;
  };
  before = open_fds();
  Server s(path.c_str(), "/nonexistent", Jemalloc(nullptr));
  ASSERT_EQ(s.Start(300), 0);
  std::this_thread::sleep_for(50ms);
  std::vector<int> taken;
  for (const int fd : open_fds()) {
    if (before.contains(fd)) continue;
    const int file = ::open("/dev/null", O_RDWR);  // Always readable, which wakes poll as well.
    ::dup2(file, fd);
    ::close(file);
    taken.push_back(fd);
  }
  EXPECT_NE(::access(path.c_str(), F_OK), 0);
  const int fd = test::ConnectTo(path);
  EXPECT_GE(fd, 0);
  ::close(fd);
  s.Stop();
  for (const int n : taken) ::close(n);
}

TEST(ServerLifecycle, TriesAgainWhenDescriptorsRunOutAtTheStart) {
  const test::TempDir dir;
  const std::string path = dir.File("1.sock");
  Server s(path.c_str(), "/nonexistent", Jemalloc(nullptr));
  rlimit old{};
  ::getrlimit(RLIMIT_NOFILE, &old);
  const rlimit none{0, old.rlim_max};
  ASSERT_EQ(s.Start(100), 0);
  ::setrlimit(RLIMIT_NOFILE, &none);
  std::this_thread::sleep_for(300ms);
  ::setrlimit(RLIMIT_NOFILE, &old);
  const int fd = test::ConnectTo(path);
  EXPECT_GE(fd, 0);
  ::close(fd);
  s.Stop();
}

TEST(ServerLifecycle, BindFailureIsNotFatal) {
  Server s("/no/such/dir/1.sock", "/nonexistent", Jemalloc(nullptr));
  EXPECT_EQ(s.Start(0), 0);
  s.Stop();
}

}  // namespace
}  // namespace reclaim
