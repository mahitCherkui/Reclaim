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

// Clears *ok if the file exists and cannot be read.
std::string_view ReadFile(int dir_fd, const char* name, FileBuffer& buf, bool* ok) {
  const int fd = ::openat(dir_fd, name, O_RDONLY | O_CLOEXEC);
  if (fd < 0) {
    if (errno != ENOENT) *ok = false;
    return {};
  }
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

uint64_t ReadLimit(int dir_fd, FileBuffer& buf, bool* ok) {
  const std::string_view text = ReadFile(dir_fd, "memory.max", buf, ok);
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

Cgroup::Cgroup(const char* dir)
    : path_(dir), dir_(::open(dir, O_RDONLY | O_DIRECTORY | O_CLOEXEC)) {}

Cgroup::~Cgroup() { dir_.Close(); }

template <typename F>
auto Cgroup::WithDir(F read) const {
  if (const int fd = dir_.get(); fd >= 0) return read(fd);
  // Not kept: the host would close it again, and this object is shared between threads.
  const int fd = ::open(path_, O_RDONLY | O_DIRECTORY | O_CLOEXEC);
  auto result = read(fd);
  if (fd >= 0) ::close(fd);
  return result;
}

uint64_t Cgroup::ReadCurrent() const {
  return WithDir([](int dir) {
    FileBuffer buf;
    bool ok = true;
    return ParseValue(ReadFile(dir, "memory.current", buf, &ok));
  });
}

uint64_t Cgroup::ReadInactiveFile() const {
  return WithDir([](int dir) {
    FileBuffer buf;
    bool ok = true;
    return ParseKeyed(ReadFile(dir, "memory.stat", buf, &ok), "inactive_file");
  });
}

bool Cgroup::ReadUsage(wire::Usage* out) const {
  return WithDir([out](int dir) {
    FileBuffer buf;
    bool ok = true;
    out->current = ParseValue(ReadFile(dir, "memory.current", buf, &ok));
    out->max = ReadLimit(dir, buf, &ok);
    out->oom_kills = ParseKeyed(ReadFile(dir, "memory.events", buf, &ok), "oom_kill");
    out->inactive_file = ParseKeyed(ReadFile(dir, "memory.stat", buf, &ok), "inactive_file");
    return ok;
  });
}

bool Cgroup::ReadStats(wire::Stats* out) const {
  return WithDir([out](int dir) {
    FileBuffer buf;
    bool ok = true;
    wire::Stats& s = *out;
    s.current = ParseValue(ReadFile(dir, "memory.current", buf, &ok));
    s.max = ReadLimit(dir, buf, &ok);
    s.oom_kills = ParseKeyed(ReadFile(dir, "memory.events", buf, &ok), "oom_kill");
    bool optional = true;  // Pressure and swap accounting can be switched off.
    s.swap = ParseValue(ReadFile(dir, "memory.swap.current", buf, &optional));
    const std::string_view stat = ReadFile(dir, "memory.stat", buf, &ok);
    s.anon = ParseKeyed(stat, "anon");
    s.inactive_file = ParseKeyed(stat, "inactive_file");
    s.active_file = ParseKeyed(stat, "active_file");
    s.shmem = ParseKeyed(stat, "shmem");
    // Buffers of sockets are counted apart from other kernel memory.
    s.kernel = ParseKeyed(stat, "kernel") + ParseKeyed(stat, "sock");
    ParsePressure(ReadFile(dir, "memory.pressure", buf, &optional), &s.psi_avg10_centi,
                  &s.psi_total_us);
    return ok;
  });
}

}  // namespace reclaim
