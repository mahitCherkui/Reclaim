#pragma once

#include <cstdint>
#include <string>

namespace burstd {

struct HeapStats {
  uint64_t allocated = 0, active = 0, resident = 0, dirty = 0, muzzy = 0;
};

HeapStats ReadHeapStats();

// Returns dirty and muzzy pages of every arena to the kernel. Returns mallctl's code.
int PurgeAll();

// The heap, cgroup and process counters as one JSON object.
std::string StatsJson();

}  // namespace burstd
