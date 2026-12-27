// Allocation-free readers for cgroup v2 memory files.
#pragma once

#include <cstdint>
#include <string_view>

#include "descriptor.h"
#include "protocol.h"

namespace reclaim {

// Parses a decimal prefix. "max" becomes UINT64_MAX; anything else becomes 0.
uint64_t ParseValue(std::string_view text);
// Finds "key value" at the start of a line. 0 if absent.
uint64_t ParseKeyed(std::string_view text, std::string_view key);
// Reads the "some" line of memory.pressure. Both are 0 if it is missing.
void ParsePressure(std::string_view text, uint64_t* avg10_centi, uint64_t* total_us);

// Reads files under one cgroup directory. A file that does not exist yields zeros, and without
// memory.max there is no limit, UINT64_MAX. One that exists and cannot be read, because the host
// has used up its descriptors, is a failure: zeros would look like a real reading. Safe to use from
// several threads.
class Cgroup {
 public:
  explicit Cgroup(const char* dir);  // which must outlive this object
  ~Cgroup();
  Cgroup(const Cgroup&) = delete;
  Cgroup& operator=(const Cgroup&) = delete;

  bool ok() const { return !dir_.empty(); }
  uint64_t ReadCurrent() const;  // memory.current alone, the cheapest reading; 0 on failure
  uint64_t ReadInactiveFile() const;
  bool ReadUsage(wire::Usage* out) const;
  bool ReadStats(wire::Stats* out) const;

 private:
  // Runs `read` with the directory, opened again if the host has closed ours.
  template <typename F>
  auto WithDir(F read) const;

  const char* path_;
  Descriptor dir_;
};

}  // namespace reclaim
