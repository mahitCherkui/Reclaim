#include "http.h"

#include <arpa/inet.h>
#include <netinet/in.h>
#include <netinet/tcp.h>
#include <poll.h>
#include <sys/socket.h>
#include <unistd.h>

#include <atomic>
#include <charconv>
#include <csignal>
#include <cstdio>
#include <cstring>
#include <string_view>
#include <thread>

namespace burstd {
namespace {

constexpr size_t kMaxHeaderBytes = 16 * 1024;
constexpr int kMaxConnections = 512;

std::atomic<bool> g_stop{false};
void OnSignal(int) { g_stop.store(true); }

bool SendAll(int fd, std::string_view data) {
  while (!data.empty()) {
    const ssize_t n = ::send(fd, data.data(), data.size(), MSG_NOSIGNAL);
    if (n < 0 && errno == EINTR) continue;
    if (n <= 0) return false;
    data.remove_prefix(static_cast<size_t>(n));
  }
  return true;
}

bool ParseRequest(std::string_view head, Request* out) {
  const std::string_view line = head.substr(0, head.find("\r\n"));
  const size_t s1 = line.find(' ');
  if (s1 == std::string_view::npos) return false;
  const size_t s2 = line.find(' ', s1 + 1);
  if (s2 == std::string_view::npos) return false;
  out->method = line.substr(0, s1);
  std::string_view target = line.substr(s1 + 1, s2 - s1 - 1);
  const size_t q = target.find('?');
  out->path = target.substr(0, q);
  if (q == std::string_view::npos) return true;
  std::string_view rest = target.substr(q + 1);
  while (!rest.empty()) {
    const size_t amp = rest.find('&');
    const std::string_view pair = rest.substr(0, amp);
    const size_t eq = pair.find('=');
    if (eq != std::string_view::npos) {
      out->query[std::string(pair.substr(0, eq))] = pair.substr(eq + 1);
    }
    if (amp == std::string_view::npos) break;
    rest.remove_prefix(amp + 1);
  }
  return true;
}

void HandleConnection(int fd, const Handler& handler) {
  const int one = 1;
  ::setsockopt(fd, IPPROTO_TCP, TCP_NODELAY, &one, sizeof(one));
  std::string buf;
  while (!g_stop.load()) {
    size_t end;
    while ((end = buf.find("\r\n\r\n")) == std::string::npos) {
      if (buf.size() > kMaxHeaderBytes) return;
      char chunk[4096];
      const ssize_t n = ::recv(fd, chunk, sizeof(chunk), 0);
      if (n < 0 && errno == EINTR) continue;
      if (n <= 0) return;
      buf.append(chunk, static_cast<size_t>(n));
    }
    Request req;
    Response resp;
    const std::string head = buf.substr(0, end);
    buf.erase(0, end + 4);  // Request bodies are not supported; none are used.
    if (ParseRequest(head, &req)) {
      resp = handler(req);
    } else {
      resp = {400, "{\"error\":\"bad request\"}\n"};
    }
    std::string out = "HTTP/1.1 " + std::to_string(resp.status) +
                      (resp.status == 200 ? " OK" : " Error") +
                      "\r\nContent-Type: " + resp.content_type +
                      "\r\nContent-Length: " + std::to_string(resp.body.size()) + "\r\n\r\n";
    out += resp.body;
    if (!SendAll(fd, out)) return;
  }
}

}  // namespace

uint64_t Request::Number(const std::string& key, uint64_t fallback) const {
  const auto it = query.find(key);
  if (it == query.end()) return fallback;
  uint64_t value = 0;
  const char* end = it->second.data() + it->second.size();
  const auto [ptr, ec] = std::from_chars(it->second.data(), end, value);
  return ec == std::errc{} && ptr == end ? value : fallback;
}

int Serve(uint16_t port, const Handler& handler) {
  struct sigaction sa{};
  sa.sa_handler = OnSignal;
  ::sigaction(SIGTERM, &sa, nullptr);
  ::sigaction(SIGINT, &sa, nullptr);

  const int listener = ::socket(AF_INET, SOCK_STREAM | SOCK_CLOEXEC, 0);
  const int one = 1;
  ::setsockopt(listener, SOL_SOCKET, SO_REUSEADDR, &one, sizeof(one));
  sockaddr_in addr{};
  addr.sin_family = AF_INET;
  addr.sin_addr.s_addr = htonl(INADDR_ANY);
  addr.sin_port = htons(port);
  if (listener < 0 || ::bind(listener, reinterpret_cast<sockaddr*>(&addr), sizeof(addr)) != 0 ||
      ::listen(listener, 256) != 0) {
    std::perror("burstd: listen");
    return 1;
  }
  std::fprintf(stderr, "burstd: listening on :%u\n", port);

  // Shared with detached threads, which may outlive this frame at exit.
  static std::atomic<int> connections{0};
  while (!g_stop.load()) {
    pollfd p{listener, POLLIN, 0};
    if (::poll(&p, 1, 200) <= 0) continue;
    const int fd = ::accept4(listener, nullptr, nullptr, SOCK_CLOEXEC);
    if (fd < 0) continue;
    if (connections.fetch_add(1) >= kMaxConnections) {
      connections.fetch_sub(1);
      ::close(fd);
      continue;
    }
    std::thread([fd, handler] {
      HandleConnection(fd, handler);
      ::close(fd);
      connections.fetch_sub(1);
    }).detach();
  }
  ::close(listener);
  std::fflush(nullptr);
  ::_exit(0);  // Skip destructors: detached threads may still be running.
}

}  // namespace burstd
