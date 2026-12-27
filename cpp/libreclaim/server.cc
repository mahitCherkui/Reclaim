#include "server.h"

#include <dlfcn.h>
#include <fcntl.h>
#include <poll.h>
#include <sys/mman.h>
#include <sys/socket.h>
#include <sys/stat.h>
#include <sys/un.h>
#include <unistd.h>

#include <algorithm>
#include <cerrno>
#include <csignal>
#include <cstdio>
#include <cstring>
#include <ctime>

namespace reclaim {
namespace {

constexpr size_t kStackSize = 256 * 1024;
constexpr uint64_t kRetryUs = 1'000'000;
constexpr int kStopTimeoutS = 5;
constexpr uint64_t kForkWaitUs = 1'000'000;
constexpr uint64_t kLostPollUs = 50'000;  // how often to look at stop_ without a pipe

// Reasons that pass by themselves.
bool OutOfResources(int error) {
  return error == EMFILE || error == ENFILE || error == ENOMEM || error == ENOBUFS;
}

void SleepUs(uint64_t us) {
  const timespec ts{static_cast<time_t>(us / 1'000'000), static_cast<long>(us % 1'000'000 * 1000)};
  ::nanosleep(&ts, nullptr);
}

uint64_t ClockNs(clockid_t clock) {
  timespec ts{};
  ::clock_gettime(clock, &ts);
  return static_cast<uint64_t>(ts.tv_sec) * 1'000'000'000 + static_cast<uint64_t>(ts.tv_nsec);
}

uint64_t NowUs() { return ClockNs(CLOCK_MONOTONIC) / 1000; }

// CPU time to fault in `bytes`, from timing the first use of 4.5 MiB. The price of a fault differs
// between machines by several times. Small pages are the dearest case: with huge pages the true
// cost is lower. The median of several batches ignores one that was interrupted, and the size gets
// past the few pages a CPU keeps ready.
uint64_t FaultCostUs(uint64_t bytes) {
  constexpr size_t kBatches = 9, kBatch = 512 * 1024;
  if (bytes < kBatches * kBatch) return 0;  // Not worth measuring.
  const auto page = static_cast<size_t>(::sysconf(_SC_PAGESIZE));
  void* map = ::mmap(nullptr, kBatches * kBatch, PROT_READ | PROT_WRITE,
                     MAP_PRIVATE | MAP_ANONYMOUS, -1, 0);
  if (map == MAP_FAILED) return 0;
  ::madvise(map, kBatches * kBatch, MADV_NOHUGEPAGE);
  auto* next = static_cast<volatile char*>(map);
  std::array<uint64_t, kBatches> took;
  for (uint64_t& t : took) {
    const uint64_t start = ClockNs(CLOCK_THREAD_CPUTIME_ID);
    for (const auto* end = next + kBatch; next < end; next += page) *next = 1;
    t = ClockNs(CLOCK_THREAD_CPUTIME_ID) - start;
  }
  ::munmap(map, kBatches * kBatch);
  std::nth_element(took.begin(), took.begin() + kBatches / 2, took.end());
  return bytes / kBatch * took[kBatches / 2] / 1000;
}

// Messages are far smaller than a socket buffer. A client that lets them pile up gets a short
// write or EAGAIN here and is dropped.
template <typename T>
bool Send(int fd, wire::Type type, const T& message) {
  wire::Buffer out;
  const size_t size = wire::Encode(out, type, message);
  return ::send(fd, out.data(), size, MSG_NOSIGNAL | MSG_DONTWAIT) == static_cast<ssize_t>(size);
}

}  // namespace

Server::Server(const char* socket_path, const char* cgroup_dir, Jemalloc jemalloc)
    : socket_path_(socket_path), cgroup_(cgroup_dir), jemalloc_(jemalloc) {}

Server::~Server() { Stop(); }

int Server::StartThread(pthread_t* thread, void* (*main)(void*), void* arg) {
  pthread_attr_t attr;
  pthread_attr_init(&attr);
  const auto page = static_cast<size_t>(::sysconf(_SC_PAGESIZE));
  const size_t size = kStackSize + (min_stack_ != nullptr ? min_stack_(&attr) : 0);
  pthread_attr_setstacksize(&attr, (size + page - 1) / page * page);
  // The new thread inherits a full signal mask, so the host's handlers never run on it.
  sigset_t all, old;
  sigfillset(&all);
  pthread_sigmask(SIG_SETMASK, &all, &old);
  const int rc = pthread_create(thread, &attr, main, arg);
  pthread_sigmask(SIG_SETMASK, &old, nullptr);
  pthread_attr_destroy(&attr);
  return rc;
}

int Server::Start(int delay_ms) {
  delay_ms_ = delay_ms;
  // glibc takes the host's thread-local variables out of the stack, and they can be larger than it.
  // This function, which the JVM uses too, says how much that is. Looked up only here: dlsym waits
  // for the loader's lock, which is held while the host loads a plugin.
  if (min_stack_ == nullptr) {
    min_stack_ = reinterpret_cast<MinStack>(::dlsym(RTLD_DEFAULT, "__pthread_get_minstack"));
  }
  purge_cpu_us_ = ClockNs(CLOCK_PROCESS_CPUTIME_ID) / 1000;
  purge_at_us_ = NowUs();
  std::array<int, 2> pipe{};
  if (::pipe2(pipe.data(), O_CLOEXEC | O_NONBLOCK) != 0) return errno;
  wake_read_ = Descriptor(pipe[0]);
  wake_write_ = Descriptor(pipe[1]);
  stop_ = wake_lost_ = false;
  const int rc = StartThread(&thread_, &Server::ThreadMain, this);
  running_ = rc == 0;
  return rc;
}

void Server::Wake() const {
  const char byte = 0;
  while (::write(wake_write_.get(), &byte, 1) < 0 && errno == EINTR) {
  }
}

void Server::Stop() {
  if (running_) {
    stop_ = true;
    Wake();
    // The thread always ends, unless a purge hangs or it never hears of this. The process is about
    // to exit, which must not hang.
    timespec until{};
    ::clock_gettime(CLOCK_REALTIME, &until);
    until.tv_sec += kStopTimeoutS;
    if (pthread_timedjoin_np(thread_, nullptr, &until) != 0) {
      ::unlink(socket_path_);
      pthread_detach(thread_);
    }
    running_ = false;
  }
  wake_read_.Close();
  wake_write_.Close();
}

// jemalloc marks an arena while it purges it, and a child forked at that moment inherits the mark:
// its copy of the arena would never be purged again, by anyone. The wait is bounded, because a slow
// fork is better than one that hangs.
void Server::BeforeFork() {
  forks_.fetch_add(1);
  for (uint64_t until = NowUs() + kForkWaitUs; in_jemalloc_ && NowUs() < until;) SleepUs(500);
}

void Server::AfterFork() { forks_.fetch_sub(1); }

int Server::PurgeBetweenForks() {
  // Whoever comes second sees the other's flag, because both are sequentially consistent.
  for (uint64_t until = NowUs() + kForkWaitUs;;) {
    in_jemalloc_ = true;
    if (forks_ == 0 || NowUs() >= until) break;
    in_jemalloc_ = false;
    SleepUs(500);
  }
  const int error = jemalloc_.Purge();
  in_jemalloc_ = false;
  return error;
}

void Server::AbandonAfterFork() {
  forks_ = 0;
  in_jemalloc_ = false;
  running_ = purging_ = purge_threaded_ = false;
  purged_ = false;
  wake_read_.Close();
  wake_write_.Close();
  listen_.Close();
  for (Client& c : clients_) Drop(c);
}

void* Server::ThreadMain(void* self) {
  pthread_setname_np(pthread_self(), "libreclaim");
  static_cast<Server*>(self)->Run();
  return nullptr;
}

Descriptor Server::Bind(int* error) const {
  sockaddr_un addr{};
  addr.sun_family = AF_UNIX;
  *error = ENAMETOOLONG;
  if (std::strlen(socket_path_) >= sizeof(addr.sun_path)) return {};
  std::strcpy(addr.sun_path, socket_path_);
  const int fd = ::socket(AF_UNIX, SOCK_STREAM | SOCK_CLOEXEC | SOCK_NONBLOCK, 0);
  *error = errno;
  if (fd < 0) return {};
  // A socket left by an earlier container with the same PID would block bind.
  ::unlink(socket_path_);
  // Mode 0 until chmod, so nobody can connect before the final permissions apply.
  // fchmod on the unbound socket sets the mode bind() gives the file.
  if (::fchmod(fd, 0) != 0 || ::bind(fd, reinterpret_cast<sockaddr*>(&addr), sizeof(addr)) != 0 ||
      ::chmod(socket_path_, 0660) != 0 || ::listen(fd, 4) != 0) {
    *error = errno;
    ::close(fd);
    return {};
  }
  *error = 0;
  return Descriptor(fd);
}

// Binds the socket, at first or after the host closed it.
void Server::Listen(uint64_t now_us) {
  int error = 0;
  listen_ = Bind(&error);
  listen_at_us_ = listen_.empty() ? now_us + kRetryUs : 0;
}

// Waits out the delay. A forked child often closes all descriptors in this time, the pipe included,
// which wakes poll as well. Only stop_ means to end.
void Server::WaitToStart() const {
  const uint64_t start = NowUs() + static_cast<uint64_t>(delay_ms_) * 1000;
  for (uint64_t now; !stop_ && (now = NowUs()) < start;) {
    pollfd wake{wake_read_.get(), POLLIN, 0};
    const uint64_t left = wake.fd < 0 ? std::min(start - now, kLostPollUs) : start - now;
    if (::poll(&wake, 1, static_cast<int>((left + 999) / 1000)) != 0 && !stop_) {
      SleepUs(std::min(start - now, kLostPollUs));
    }
  }
}

void Server::Run() {
  WaitToStart();
  if (stop_) return;
  int error = 0;
  listen_ = Bind(&error);
  if (listen_.empty()) {
    const bool passing = OutOfResources(error);
    std::fprintf(stderr, "libreclaim: cannot listen on %s: %s; %s\n", socket_path_,
                 std::strerror(error), passing ? "trying again" : "disabled");
    if (!passing) return;
    listen_at_us_ = NowUs() + kRetryUs;
  }
  while (!stop_) {
    // Look at every number before using it: the host may have closed or reused any of them.
    const uint64_t before = NowUs();
    if (listen_at_us_ != 0 ? before >= listen_at_us_ : listen_.get() < 0) {
      if (listen_.get() < 0) {
        Listen(before);
      } else {
        listen_at_us_ = 0;
      }
    }
    wake_lost_ = wake_read_.get() < 0 || wake_write_.get() < 0;
    std::array<pollfd, kMaxClients + 2> fds;
    fds[0] = {wake_read_.get(), POLLIN, 0};
    fds[1] = {listen_at_us_ == 0 ? listen_.get() : -1, POLLIN, 0};
    for (size_t i = 0; i < kMaxClients; ++i) {
      Client& c = clients_[i];
      if (!c.fd.empty() && c.fd.get() < 0) Drop(c);
      fds[i + 2] = {c.purging ? -1 : c.fd.get(), POLLIN, 0};
    }
    if (::poll(fds.data(), fds.size(), PollTimeoutMs()) < 0 && errno != EINTR) {
      SleepUs(kLostPollUs);  // Out of memory, or the host lowered its limit on descriptors.
      continue;
    }
    if (fds[0].revents != 0) {
      std::array<char, 16> drain;
      while (::read(wake_read_.get(), drain.data(), drain.size()) > 0) {
      }
    }
    if (stop_) break;
    if (purged_.load(std::memory_order_acquire)) FinishPurge();
    for (size_t i = 0; i < kMaxClients; ++i) {
      if (fds[i + 2].revents != 0 && !OnReadable(clients_[i])) Drop(clients_[i]);
    }
    const uint64_t now = NowUs();
    for (Client& c : clients_) {
      if (c.watching && now >= c.next_us && !Report(c, now)) Drop(c);
    }
    if (fds[1].revents != 0) Accept(now);
  }
  if (purge_threaded_) pthread_join(purge_thread_, nullptr);
  purge_threaded_ = purging_ = false;
  purged_ = false;
  for (Client& c : clients_) Drop(c);
  listen_.Close();
  ::unlink(socket_path_);
}

void Server::Drop(Client& c) {
  c.fd.Close();
  c.used = 0;
  c.watching = c.purging = false;
}

void Server::StartWatch(Client& c, const wire::Watch& watch) {
  // Bounded, so no client can make this thread spin.
  c.interval_us = std::clamp<uint64_t>(watch.interval_ms, 10, 1000) * 1000;
  c.period_us = std::clamp<uint64_t>(watch.period_ms, 100, 10'000) * 1000;
  c.above = watch.above;
  c.working_set = watch.working_set != 0;
  c.next_us = c.due_us = NowUs();
  c.watching = true;
}

bool Server::Report(Client& c, uint64_t now_us) const {
  if (c.above != UINT64_MAX) {
    // Page cache can only lower the figure, so most of the time one small file is enough, and two
    // for a service that keeps a lot of it.
    wire::Usage usage;
    usage.current = cgroup_.ReadCurrent();
    if (usage.current >= c.above && c.working_set) {
      usage.inactive_file = cgroup_.ReadInactiveFile();
    }
    if (wire::WorkingSet(usage) >= c.above) {
      const uint64_t current = usage.current;
      if (cgroup_.ReadUsage(&usage)) {
        usage.current = current;  // Usage may have fallen since, and there is no second report.
        c.above = UINT64_MAX;
        if (!Send(c.fd.get(), wire::Type::kUsage, usage)) return false;
      }
    }
  }
  if (now_us >= c.due_us) {
    // During a purge jemalloc's locks are busy, and waiting for them would delay the next crossing.
    // If the files cannot be read there is no report, and the sidecar notices the silence.
    wire::Usage usage;
    wire::Stats stats;
    if (purging_) {
      if (cgroup_.ReadUsage(&usage) && !Send(c.fd.get(), wire::Type::kUsage, usage)) return false;
    } else if (ReadStats(&stats) && !Send(c.fd.get(), wire::Type::kStats, stats)) {
      return false;
    }
    c.due_us = now_us + c.period_us;
  }
  // Waking up costs far more than looking, so the last check of a period is the report itself.
  c.next_us = c.above == UINT64_MAX ? c.due_us : std::min(now_us + c.interval_us, c.due_us);
  return true;
}

int Server::PollTimeoutMs() const {
  uint64_t next = listen_at_us_ != 0 ? listen_at_us_ : UINT64_MAX;
  for (const Client& c : clients_) {
    if (c.watching) next = std::min(next, c.next_us);
  }
  const uint64_t now = NowUs();
  if (wake_lost_) next = std::min(next, now + kRetryUs);
  if (next == UINT64_MAX) return -1;
  return next <= now ? 0 : static_cast<int>((next - now + 999) / 1000);
}

bool Server::ReadStats(wire::Stats* out) const {
  if (!cgroup_.ReadStats(out)) return false;
  jemalloc_.ReadStats(out);
  return true;
}

void Server::Accept(uint64_t now_us) {
  const int fd = ::accept4(listen_.get(), nullptr, nullptr, SOCK_CLOEXEC | SOCK_NONBLOCK);
  if (fd < 0) {
    // The client stays in the queue, so without a pause poll would return at once, over and over.
    if (OutOfResources(errno)) {
      listen_at_us_ = now_us + kRetryUs;
    }
    return;
  }
  for (Client& c : clients_) {
    if (c.fd.empty()) {
      c.fd = Descriptor(fd);
      return;
    }
  }
  ::close(fd);  // Full: refuse rather than queue.
}

bool Server::OnReadable(Client& c) {
  const ssize_t n = ::recv(c.fd.get(), c.in.data() + c.used, c.in.size() - c.used, 0);
  if (n < 0) return errno == EINTR || errno == EAGAIN;
  if (n == 0) return false;
  c.used += static_cast<size_t>(n);
  return Parse(c);
}

bool Server::Parse(Client& c) {
  while (c.used >= wire::kHeaderSize && !c.purging) {
    const auto header = wire::ParseHeader({c.in.data(), c.used});
    if (!header) return false;  // Not our protocol: there is no way to resynchronize.
    const size_t total = wire::kHeaderSize + header->length;
    if (c.used < total) return true;
    c.watching = false;
    if (header->type == wire::Type::kWatch) {
      StartWatch(c, wire::Decode<wire::Watch>({c.in.data() + wire::kHeaderSize, header->length}));
    } else if (!Reply(c, *header)) {
      return false;
    }
    c.used -= total;
    std::memmove(c.in.data(), c.in.data() + total, c.used);
  }
  return true;
}

bool Server::Reply(Client& c, wire::Header request) {
  const int fd = c.fd.get();
  switch (request.type) {
    case wire::Type::kGetUsage: {
      wire::Usage usage;
      if (!cgroup_.ReadUsage(&usage)) return Send(fd, wire::Type::kError, wire::Error{EIO});
      return Send(fd, wire::Type::kUsage, usage);
    }
    case wire::Type::kGetStats: {
      if (purging_) return Send(fd, wire::Type::kError, wire::Error{EBUSY});
      wire::Stats stats;
      if (!ReadStats(&stats)) return Send(fd, wire::Type::kError, wire::Error{EIO});
      return Send(fd, wire::Type::kStats, stats);
    }
    case wire::Type::kPurge:
      if (purging_) return Send(fd, wire::Type::kError, wire::Error{EBUSY});
      BeginPurge(c);
      return true;
    default:
      return Send(fd, wire::Type::kError, wire::Error{EINVAL});
  }
}

// Purging gigabytes can take a second, in which usage can cross a watermark. So it gets a thread of
// its own, for as long as it takes. Without one, late is better than never.
void Server::BeginPurge(Client& c) {
  purging_ = c.purging = true;
  purge_threaded_ = StartThread(&purge_thread_, &Server::PurgeMain, this) == 0;
  if (!purge_threaded_) DoPurge();
}

void* Server::PurgeMain(void* self) {
  pthread_setname_np(pthread_self(), "reclaim-purge");
  static_cast<Server*>(self)->DoPurge();
  return nullptr;
}

void Server::DoPurge() {
  wire::Purged p;
  p.before = cgroup_.ReadCurrent();
  const uint64_t start = NowUs(), cpu = ClockNs(CLOCK_THREAD_CPUTIME_ID);
  purge_error_ = PurgeBetweenForks();
  p.duration_us = NowUs() - start;
  p.cost_us = (ClockNs(CLOCK_THREAD_CPUTIME_ID) - cpu) / 1000;
  p.after = cgroup_.ReadCurrent();
  // Without both figures the result would claim that everything was freed.
  if (purge_error_ == 0 && (p.before == 0 || p.after == 0)) purge_error_ = EIO;
  if (p.after < p.before) p.cost_us += FaultCostUs(p.before - p.after);
  const uint64_t used = ClockNs(CLOCK_PROCESS_CPUTIME_ID) / 1000;
  p.cpu_us = used - purge_cpu_us_;
  p.elapsed_us = start - purge_at_us_;
  if (purge_error_ == 0) {
    purge_cpu_us_ = used;
    purge_at_us_ = start;
  }
  purge_result_ = p;
  purged_.store(true, std::memory_order_release);
  Wake();
}

void Server::FinishPurge() {
  if (purge_threaded_) pthread_join(purge_thread_, nullptr);
  purge_threaded_ = purging_ = false;
  purged_ = false;
  for (Client& c : clients_) {
    if (!c.purging) continue;  // It may have gone away meanwhile.
    c.purging = false;
    const bool sent = purge_error_ == 0 ? Send(c.fd.get(), wire::Type::kPurged, purge_result_)
                                        : Send(c.fd.get(), wire::Type::kError,
                                               wire::Error{static_cast<uint64_t>(purge_error_)});
    // Then whatever the client asked meanwhile.
    if (!sent || !Parse(c)) Drop(c);
  }
}

}  // namespace reclaim
