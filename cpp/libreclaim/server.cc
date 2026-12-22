#include "server.h"

#include <fcntl.h>
#include <poll.h>
#include <sys/eventfd.h>
#include <sys/socket.h>
#include <sys/stat.h>
#include <sys/un.h>
#include <unistd.h>

#include <cerrno>
#include <csignal>
#include <cstdio>
#include <cstring>
#include <ctime>

namespace reclaim {
namespace {

constexpr size_t kStackSize = 256 * 1024;

void CloseFd(int& fd) {
  if (fd >= 0) ::close(fd);
  fd = -1;
}

uint64_t NowUs() {
  timespec ts{};
  ::clock_gettime(CLOCK_MONOTONIC, &ts);
  return static_cast<uint64_t>(ts.tv_sec) * 1'000'000 + static_cast<uint64_t>(ts.tv_nsec) / 1000;
}

}  // namespace

Server::Server(const char* socket_path, const char* cgroup_dir, Jemalloc jemalloc)
    : socket_path_(socket_path), cgroup_(cgroup_dir), jemalloc_(jemalloc) {}

Server::~Server() { Stop(); }

int Server::Start(int delay_ms) {
  delay_ms_ = delay_ms;
  stop_fd_ = ::eventfd(0, EFD_CLOEXEC);
  if (stop_fd_ < 0) return errno;

  pthread_attr_t attr;
  pthread_attr_init(&attr);
  pthread_attr_setstacksize(&attr, kStackSize);
  // The new thread inherits a full signal mask, so the host's handlers never run on it.
  sigset_t all, old;
  sigfillset(&all);
  pthread_sigmask(SIG_SETMASK, &all, &old);
  const int rc = pthread_create(&thread_, &attr, &Server::ThreadMain, this);
  pthread_sigmask(SIG_SETMASK, &old, nullptr);
  pthread_attr_destroy(&attr);
  running_ = rc == 0;
  return rc;
}

void Server::Stop() {
  if (running_) {
    const uint64_t one = 1;
    while (::write(stop_fd_, &one, sizeof(one)) < 0 && errno == EINTR) {
    }
    pthread_join(thread_, nullptr);
    running_ = false;
  }
  CloseFd(stop_fd_);
}

void Server::AbandonAfterFork() {
  running_ = false;
  CloseFd(stop_fd_);
  CloseFd(listen_fd_);
  for (Client& c : clients_) {
    CloseFd(c.fd);
    c.used = 0;
  }
}

void* Server::ThreadMain(void* self) {
  pthread_setname_np(pthread_self(), "libreclaim");
  static_cast<Server*>(self)->Run();
  return nullptr;
}

int Server::Bind() const {
  sockaddr_un addr{};
  addr.sun_family = AF_UNIX;
  if (std::strlen(socket_path_) >= sizeof(addr.sun_path)) return -ENAMETOOLONG;
  std::strcpy(addr.sun_path, socket_path_);
  const int fd = ::socket(AF_UNIX, SOCK_STREAM | SOCK_CLOEXEC | SOCK_NONBLOCK, 0);
  if (fd < 0) return -errno;
  // A socket left by an earlier container with the same PID would block bind.
  ::unlink(socket_path_);
  // Mode 0 until chmod, so nobody can connect before the final permissions apply.
  // fchmod on the unbound socket sets the mode bind() gives the file.
  if (::fchmod(fd, 0) != 0 || ::bind(fd, reinterpret_cast<sockaddr*>(&addr), sizeof(addr)) != 0 ||
      ::chmod(socket_path_, 0660) != 0 || ::listen(fd, 4) != 0) {
    const int err = errno;
    ::close(fd);
    return -err;
  }
  return fd;
}

void Server::Run() {
  pollfd stop{stop_fd_, POLLIN, 0};
  if (delay_ms_ > 0 && ::poll(&stop, 1, delay_ms_) > 0) return;
  listen_fd_ = Bind();
  if (listen_fd_ < 0) {
    std::fprintf(stderr, "libreclaim: cannot listen on %s: %s; disabled\n", socket_path_,
                 std::strerror(-listen_fd_));
    listen_fd_ = -1;
    return;
  }
  for (;;) {
    std::array<pollfd, kMaxClients + 2> fds;
    fds[0] = {stop_fd_, POLLIN, 0};
    fds[1] = {listen_fd_, POLLIN, 0};
    for (size_t i = 0; i < kMaxClients; ++i) fds[i + 2] = {clients_[i].fd, POLLIN, 0};
    if (::poll(fds.data(), fds.size(), -1) < 0) {
      if (errno == EINTR) continue;
      break;
    }
    if (fds[0].revents != 0) break;
    for (size_t i = 0; i < kMaxClients; ++i) {
      if (fds[i + 2].revents != 0 && !OnReadable(clients_[i])) {
        CloseFd(clients_[i].fd);
        clients_[i].used = 0;
      }
    }
    if (fds[1].revents != 0) Accept();
  }
  for (Client& c : clients_) CloseFd(c.fd);
  CloseFd(listen_fd_);
  ::unlink(socket_path_);
}

void Server::Accept() {
  int fd = ::accept4(listen_fd_, nullptr, nullptr, SOCK_CLOEXEC | SOCK_NONBLOCK);
  if (fd < 0) return;
  for (Client& c : clients_) {
    if (c.fd < 0) {
      c.fd = fd;
      return;
    }
  }
  CloseFd(fd);  // Full: refuse rather than queue.
}

bool Server::OnReadable(Client& c) {
  const ssize_t n = ::recv(c.fd, c.in.data() + c.used, c.in.size() - c.used, 0);
  if (n < 0) return errno == EINTR || errno == EAGAIN;
  if (n == 0) return false;
  c.used += static_cast<size_t>(n);
  while (c.used >= wire::kHeaderSize) {
    const auto header = wire::ParseHeader({c.in.data(), c.used});
    if (!header) return false;  // Not our protocol: there is no way to resynchronize.
    const size_t total = wire::kHeaderSize + header->length;
    if (c.used < total) return true;
    if (!Reply(c.fd, *header)) return false;
    c.used -= total;
    std::memmove(c.in.data(), c.in.data() + total, c.used);
  }
  return true;
}

bool Server::Reply(int fd, wire::Header request) {
  wire::Buffer out;
  size_t size = 0;
  switch (request.type) {
    case wire::Type::kGetUsage:
      size = wire::Encode(out, wire::Type::kUsage, cgroup_.ReadUsage());
      break;
    case wire::Type::kGetStats: {
      wire::Stats s;
      cgroup_.ReadStats(&s);
      jemalloc_.ReadStats(&s);
      size = wire::Encode(out, wire::Type::kStats, s);
      break;
    }
    case wire::Type::kPurge: {
      wire::Purged p;
      p.before = cgroup_.ReadUsage().current;
      const uint64_t start = NowUs();
      const int rc = jemalloc_.Purge();
      p.duration_us = NowUs() - start;
      p.after = cgroup_.ReadUsage().current;
      size = rc == 0
                 ? wire::Encode(out, wire::Type::kPurged, p)
                 : wire::Encode(out, wire::Type::kError, wire::Error{static_cast<uint64_t>(rc)});
      break;
    }
    default:
      size = wire::Encode(out, wire::Type::kError, wire::Error{EINVAL});
  }
  // Replies are far smaller than a socket buffer. A client that lets them pile
  // up gets a short write or EAGAIN here and is dropped.
  return ::send(fd, out.data(), size, MSG_NOSIGNAL | MSG_DONTWAIT) == static_cast<ssize_t>(size);
}

}  // namespace reclaim
