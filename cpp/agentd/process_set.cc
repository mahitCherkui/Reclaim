#include "process_set.h"

#include <poll.h>
#include <sys/socket.h>
#include <sys/un.h>
#include <unistd.h>

#include <algorithm>
#include <cerrno>
#include <cstring>
#include <filesystem>
#include <set>

namespace reclaim::agent {
namespace {

using std::chrono::milliseconds;
constexpr milliseconds kUsageTimeout{500};
constexpr milliseconds kStatsTimeout{2000};
constexpr milliseconds kPurgeTimeout{30000};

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

std::optional<std::vector<uint8_t>> LibConnection::Exchange(wire::Type request, wire::Type expect,
                                                            milliseconds timeout) {
  const auto deadline = Clock::now() + timeout;
  wire::Buffer out;
  const size_t size = wire::Encode(out, request);
  const auto send = [&] {
    return ::send(fd_, out.data(), size, MSG_NOSIGNAL) == static_cast<ssize_t>(size);
  };
  // A cached connection may belong to a process that restarted. Nothing was
  // delivered if send fails, so one retry on a new connection is safe.
  if (fd_ < 0 || !send()) {
    Close();
    if (!Connect() || !send()) {
      Close();
      return std::nullopt;
    }
  }
  std::array<uint8_t, wire::kHeaderSize> head;
  if (ReadExact(head.data(), head.size(), deadline)) {
    if (const auto header = wire::ParseHeader(head)) {
      std::vector<uint8_t> payload(header->length);
      if (ReadExact(payload.data(), payload.size(), deadline)) {
        // An error reply leaves the stream aligned, so the connection stays open.
        if (header->type == wire::Type::kError) return std::nullopt;
        if (header->type == expect) return payload;
      }
    }
  }
  Close();  // A late reply must not be read as the answer to the next request.
  return std::nullopt;
}

void ProcessSet::Refresh(Pool& pool) const {
  std::set<std::string> present;
  std::error_code ec;
  for (std::filesystem::directory_iterator it(dir_, ec), end; !ec && it != end; it.increment(ec)) {
    if (it->path().extension() == ".sock") present.insert(it->path().string());
  }
  std::erase_if(pool.connections, [&](const auto& kv) { return !present.contains(kv.first); });
  for (const std::string& path : present) {
    auto& slot = pool.connections[path];
    if (!slot) slot = std::make_unique<LibConnection>(path);
  }
}

std::optional<wire::Usage> ProcessSet::Usage() {
  const std::scoped_lock lock(fast_.mu);
  Refresh(fast_);
  // Every process sees the same cgroup, so the first answer is enough.
  for (auto& [path, conn] : fast_.connections) {
    if (auto u =
            conn->Call<wire::Usage>(wire::Type::kGetUsage, wire::Type::kUsage, kUsageTimeout)) {
      return u;
    }
  }
  return std::nullopt;
}

std::optional<CombinedStats> ProcessSet::Stats() {
  const std::scoped_lock lock(slow_.mu);
  return StatsLocked();
}

std::optional<CombinedStats> ProcessSet::TryStats() {
  const std::unique_lock lock(slow_.mu, std::try_to_lock);
  if (!lock.owns_lock()) return std::nullopt;
  return StatsLocked();
}

std::optional<CombinedStats> ProcessSet::StatsLocked() {
  Refresh(slow_);
  std::optional<CombinedStats> total;
  for (auto& [path, conn] : slow_.connections) {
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

std::optional<wire::Purged> ProcessSet::Purge() {
  const std::scoped_lock lock(slow_.mu);
  Refresh(slow_);
  std::optional<wire::Purged> total;
  for (auto& [path, conn] : slow_.connections) {
    const auto p = conn->Call<wire::Purged>(wire::Type::kPurge, wire::Type::kPurged, kPurgeTimeout);
    if (!p) continue;
    if (!total) {
      total = p;
      continue;
    }
    total->after = p->after;
    total->duration_us += p->duration_us;
  }
  return total;
}

}  // namespace reclaim::agent
