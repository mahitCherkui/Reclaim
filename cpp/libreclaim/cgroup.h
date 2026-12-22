// Allocation-free readers for cgroup v2 memory files.
#pragma once

#include <cstdint>
#include <string_view>

#include "protocol.h"

namespace reclaim {

// Parses a decimal prefix. "max" becomes UINT64_MAX; anything else becomes 0.
uint64_t ParseValue(std::string_view text);
// Finds "key value" at the start of a line. 0 if absent.
uint64_t ParseKeyed(std::string_view text, std::string_view key);
// Reads the "some" line of memory.pressure. Both are 0 if it is missing.
void ParsePressure(std::string_view text, uint64_t* avg10_centi, uint64_t* total_us);

// Reads files under one cgroup directory. A missing file yields zeros; a missing
// memory.max yields UINT64_MAX, meaning no limit.
class Cgroup {
 public:
  explicit Cgroup(const char* dir);
  ~Cgroup();
  Cgroup(const Cgroup&) = delete;
  Cgroup& operator=(const Cgroup&) = delete;

  bool ok() const { return dir_fd_ >= 0; }
  wire::Usage ReadUsage() const;
  void ReadStats(wire::Stats* out) const;

 private:
  int dir_fd_;
};

}  // namespace reclaim
