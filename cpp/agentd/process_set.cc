#include "process_set.h"

#include <poll.h>
#include <sys/socket.h>
#include <sys/stat.h>
#include <sys/un.h>
#include <unistd.h>

#include <algorithm>
#include <cerrno>
#include <cstring>
#include <ctime>
#include <filesystem>
#include <set>

namespace reclaim::agent {
namespace {

using std::chrono::milliseconds;
constexpr milliseconds kStatsTimeout{2000};
constexpr milliseconds kPurgeTimeout{8000};  // For all processes. The operator gives up after 10 s.
constexpr time_t kStaleAfterS = 10;          // far longer than between bind() and listen()

std::set<std::string> Sockets(const std::string& dir) {
  std::set<std::string> found;
  std::error_code ec;
  for (std::filesystem::directory_iterator it(dir, ec), end; !ec && it != end; it.increment(ec)) {
    if (it->path().extension() == ".sock") found.insert(it->path().string());
  }
  return found;
}

}  // namespace

void LibConnection::Close() {
  if (fd_ >= 0) ::close(fd_);
  fd_ = -1;
}

bool LibConnection::Connect() {
  sockaddr_un addr{};
  addr.sun_family = AF_UNIX;
  if (path_.size() >= sizeof(addr.sun_path)) return false;
  std::memcpy(addr.sun_path, path_.c_str(), path_.size() + 1);
  fd_ = ::socket(AF_UNIX, SOCK_STREAM | SOCK_CLOEXEC | SOCK_NONBLOCK, 0);
  if (fd_ >= 0 && ::connect(fd_, reinterpret_cast<sockaddr*>(&addr), sizeof(addr)) == 0)
    return true;
  // A process that is killed leaves its socket behind. Restarts would pile them up, and with more
  // than one, each heartbeat has to ask all of them.
  if (fd_ >= 0 && errno == ECONNREFUSED) {
    struct stat st{};
    if (::stat(path_.c_str(), &st) == 0 && ::time(nullptr) - st.st_mtime > kStaleAfterS) {
      ::unlink(path_.c_str());
    }
  }
  Close();
  return false;
}

bool LibConnection::ReadExact(uint8_t* out, size_t n, Clock::time_point deadline) {
  while (n > 0) {
    const auto left = std::chrono::ceil<milliseconds>(deadline - Clock::now()).count();
    if (left <= 0) return false;
    pollfd p{fd_, POLLIN, 0};
    const int ready = ::poll(&p, 1, static_cast<int>(left));
    if (ready < 0 && errno == EINTR) continue;
    if (ready <= 0) return false;
    const ssize_t got = ::recv(fd_, out, n, 0);
    if (got < 0 && (errno == EINTR || errno == EAGAIN)) continue;
    if (got <= 0) return false;
    out += got;
    n -= static_cast<size_t>(got);
  }
  return true;
}

bool LibConnection::Send(std::span<const uint8_t> request) {
  const auto send = [&] {
    return ::send(fd_, request.data(), request.size(), MSG_NOSIGNAL) ==
           static_cast<ssize_t>(request.size());
  };
  // A cached connection may belong to a process that restarted. Nothing was
  // delivered if send fails, so one retry on a new connection is safe.
  reached_ = true;
  if (fd_ >= 0 && send()) return true;
  Close();
  if (Connect() && send()) return true;
  reached_ = false;
  Close();
  return false;
}

bool LibConnection::Readable(milliseconds timeout) const {
  pollfd p{fd_, POLLIN, 0};
  return ::poll(&p, 1, static_cast<int>(timeout.count())) > 0;
}

std::optional<LibConnection::Message> LibConnection::Receive(milliseconds timeout) {
  const auto deadline = Clock::now() + timeout;
  std::array<uint8_t, wire::kHeaderSize> head;
  if (ReadExact(head.data(), head.size(), deadline)) {
    if (const auto header = wire::ParseHeader(head)) {
      Message m{header->type, std::vector<uint8_t>(header->length)};
      if (ReadExact(m.payload.data(), m.payload.size(), deadline)) return m;
    }
  }
  Close();  // A late reply must not be read as the answer to the next request.
  return std::nullopt;
}

std::optional<std::vector<uint8_t>> LibConnection::Exchange(std::span<const uint8_t> request,
                                                            wire::Type expect,
                                                            milliseconds timeout) {
  if (!Send(request)) return std::nullopt;
  auto reply = Receive(timeout);
  if (!reply) return std::nullopt;
  if (reply->type == expect) return std::move(reply->payload);
  // An error reply leaves the stream aligned, so the connection stays open.
  if (reply->type != wire::Type::kError) Close();
  return std::nullopt;
}

bool Watcher::Next(milliseconds timeout, std::optional<Reading>* out) {
  out->reset();
  if (!conn_) return Connect(out);
  const auto left = std::chrono::ceil<milliseconds>(overdue_ - Clock::now());
  if (conn_->Readable(std::clamp(left, milliseconds(0), timeout))) {
    if ((*out = Read())) return true;
  } else if (Clock::now() < overdue_) {
    return true;
  }
  return Connect(out);
}

void Watcher::Rearm() {
  if (conn_ && !Subscribe()) conn_.reset();
}

bool Watcher::Connect(std::optional<Reading>* out) {
  for (const std::string& path : Sockets(dir_)) {
    conn_ = std::make_unique<LibConnection>(path);
    if (Subscribe() && (*out = Read())) return true;  // The first reading comes at once.
  }
  conn_.reset();
  return false;
}

bool Watcher::Subscribe() {
  wire::Buffer out;
  return conn_->Send({out.data(), wire::Encode(out, wire::Type::kWatch, watch_)});
}

std::optional<Reading> Watcher::Read() {
  const auto message = conn_->Receive(kStatsTimeout);
  if (!message) return std::nullopt;
  overdue_ = Clock::now() + milliseconds(watch_.period_ms) + kStatsTimeout;
  if (message->type == wire::Type::kUsage) {
    return Reading{
        .usage = wire::Decode<wire::Usage>(message->payload), .periodic = false, .stats = {}};
  }
  if (message->type != wire::Type::kStats) return std::nullopt;
  // An open connection outlives its socket file. Without the file there are no statistics or
  // purges, so the readings must stop too, or the operator would believe that all is well.
  const auto present = Sockets(dir_);
  if (!present.contains(conn_->path())) return std::nullopt;
  const auto s = wire::Decode<wire::Stats>(message->payload);
  Reading r{
      .usage = {s.current, s.max, s.oom_kills, s.inactive_file}, .periodic = true, .stats = {}};
  if (present.size() == 1) r.stats = s;
  return r;
}

void ProcessSet::Refresh() {
  const auto present = Sockets(dir_);
  std::erase_if(connections_, [&](const auto& kv) { return !present.contains(kv.first); });
  for (const std::string& path : present) {
    auto& slot = connections_[path];
    if (!slot) slot = std::make_unique<LibConnection>(path);
  }
}

std::optional<CombinedStats> ProcessSet::Stats() {
  const std::scoped_lock lock(mu_);
  return StatsLocked();
}

std::optional<CombinedStats> ProcessSet::TryStats() {
  const std::unique_lock lock(mu_, std::try_to_lock);
  if (!lock.owns_lock()) return std::nullopt;
  return StatsLocked();
}

std::optional<CombinedStats> ProcessSet::StatsLocked() {
  Refresh();
  std::optional<CombinedStats> total;
  for (auto& [path, conn] : connections_) {
    const auto s =
        conn->Call<wire::Stats>(wire::Type::kGetStats, wire::Type::kStats, kStatsTimeout);
    if (!s) continue;
    if (!total) {
      total = CombinedStats{*s, 1};
      continue;
    }
    ++total->processes;
    total->stats.allocated += s->allocated;
    total->stats.active += s->active;
    total->stats.resident += s->resident;
    total->stats.dirty += s->dirty;
    total->stats.muzzy += s->muzzy;
  }
  return total;
}

std::optional<wire::Purged> ProcessSet::Purge(size_t* asked) {
  const std::scoped_lock lock(mu_);
  Refresh();
  const auto deadline = std::chrono::steady_clock::now() + kPurgeTimeout;
  std::optional<wire::Purged> total;
  for (auto& [path, conn] : connections_) {
    const auto left = std::chrono::ceil<milliseconds>(deadline - std::chrono::steady_clock::now());
    if (left <= milliseconds(0)) break;
    const auto p = conn->Call<wire::Purged>(wire::Type::kPurge, wire::Type::kPurged, left);
    if (conn->reached()) ++*asked;
    if (!p) continue;
    if (!total) {
      total = p;
      continue;
    }
    total->after = p->after;
    total->duration_us += p->duration_us;
    total->cost_us += p->cost_us;
    total->cpu_us += p->cpu_us;
    total->elapsed_us = std::max(total->elapsed_us, p->elapsed_us);
  }
  return total;
}

}  // namespace reclaim::agent
