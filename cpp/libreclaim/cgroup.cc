#include "cgroup.h"

#include <fcntl.h>
#include <unistd.h>

#include <array>
#include <cerrno>

namespace reclaim {
namespace {

// memory.stat is about 1.5 KiB on Linux 6.8. A longer file is truncated, which
// only matters if a key we need moves past this size.
using FileBuffer = std::array<char, 8192>;

std::string_view ReadFile(int dir_fd, const char* name, FileBuffer& buf) {
  const int fd = ::openat(dir_fd, name, O_RDONLY | O_CLOEXEC);
  if (fd < 0) return {};
  size_t used = 0;
  while (used < buf.size()) {
    const ssize_t n = ::read(fd, buf.data() + used, buf.size() - used);
    if (n < 0 && errno == EINTR) continue;
    if (n <= 0) break;
    used += static_cast<size_t>(n);
  }
  ::close(fd);
  return {buf.data(), used};
}

uint64_t ReadLimit(int dir_fd, FileBuffer& buf) {
  const std::string_view text = ReadFile(dir_fd, "memory.max", buf);
  return text.empty() ? UINT64_MAX : ParseValue(text);
}

}  // namespace

uint64_t ParseValue(std::string_view text) {
  if (text.starts_with("max")) return UINT64_MAX;
  uint64_t v = 0;
  for (const char c : text) {
    if (c < '0' || c > '9') break;
    const auto digit = static_cast<uint64_t>(c - '0');
    if (v > (UINT64_MAX - digit) / 10) return UINT64_MAX;
    v = v * 10 + digit;
  }
  return v;
}

uint64_t ParseKeyed(std::string_view text, std::string_view key) {
  while (!text.empty()) {
    const size_t eol = text.find('\n');
    const std::string_view line = text.substr(0, eol);
    if (line.size() > key.size() && line.starts_with(key) && line[key.size()] == ' ') {
      return ParseValue(line.substr(key.size() + 1));
    }
    if (eol == std::string_view::npos) break;
    text.remove_prefix(eol + 1);
  }
  return 0;
}

void ParsePressure(std::string_view text, uint64_t* avg10_centi, uint64_t* total_us) {
  *avg10_centi = 0;
  *total_us = 0;
  if (!text.starts_with("some ")) return;
  text = text.substr(0, text.find('\n'));
  if (const size_t at = text.find("avg10="); at != std::string_view::npos) {
    const std::string_view value = text.substr(at + 6);
    *avg10_centi = ParseValue(value) * 100;
    // The kernel always prints two decimals.
    if (const size_t dot = value.find('.');
        dot != std::string_view::npos && dot + 2 < value.size()) {
      *avg10_centi += ParseValue(value.substr(dot + 1, 2));
    }
  }
  if (const size_t at = text.find("total="); at != std::string_view::npos) {
    *total_us = ParseValue(text.substr(at + 6));
  }
}

Cgroup::Cgroup(const char* dir) : dir_fd_(::open(dir, O_RDONLY | O_DIRECTORY | O_CLOEXEC)) {}

Cgroup::~Cgroup() {
  if (dir_fd_ >= 0) ::close(dir_fd_);
}

wire::Usage Cgroup::ReadUsage() const {
  FileBuffer buf;
  wire::Usage u;
  u.current = ParseValue(ReadFile(dir_fd_, "memory.current", buf));
  u.max = ReadLimit(dir_fd_, buf);
  u.oom_kills = ParseKeyed(ReadFile(dir_fd_, "memory.events", buf), "oom_kill");
  return u;
}

void Cgroup::ReadStats(wire::Stats* out) const {
  const wire::Usage u = ReadUsage();
  out->current = u.current;
  out->max = u.max;
  out->oom_kills = u.oom_kills;
  FileBuffer buf;
  const std::string_view stat = ReadFile(dir_fd_, "memory.stat", buf);
  out->anon = ParseKeyed(stat, "anon");
  out->inactive_file = ParseKeyed(stat, "inactive_file");
  ParsePressure(ReadFile(dir_fd_, "memory.pressure", buf), &out->psi_avg10_centi,
                &out->psi_total_us);
}

}  // namespace reclaim
