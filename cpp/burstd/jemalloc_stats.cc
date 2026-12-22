#include "jemalloc_stats.h"

#include <jemalloc/jemalloc.h>
#include <sys/resource.h>

#include <fstream>
#include <sstream>

#define RECLAIM_STR2(x) #x
#define RECLAIM_STR(x) RECLAIM_STR2(x)
#define ALL_ARENAS RECLAIM_STR(MALLCTL_ARENAS_ALL)

namespace burstd {
namespace {

uint64_t ReadSize(const char* name) {
  size_t value = 0;
  size_t len = sizeof(value);
  return mallctl(name, &value, &len, nullptr, 0) == 0 ? value : 0;
}

uint64_t CgroupValue(const char* path) {
  std::ifstream in(path);
  uint64_t v = 0;
  in >> v;  // "max" fails to parse and stays 0, which means "no limit" here.
  return v;
}

uint64_t CgroupStat(const char* path, const std::string& key) {
  std::ifstream in(path);
  std::string k;
  uint64_t v = 0;
  while (in >> k >> v) {
    if (k == key) return v;
  }
  return 0;
}

}  // namespace

HeapStats ReadHeapStats() {
  uint64_t epoch = 1;  // jemalloc caches its statistics until epoch is written.
  size_t len = sizeof(epoch);
  mallctl("epoch", &epoch, &len, &epoch, sizeof(epoch));
  // jemalloc's page, not the kernel's: arm64 builds default to 64 KiB pages.
  const uint64_t page = ReadSize("arenas.page");
  HeapStats s;
  s.allocated = ReadSize("stats.allocated");
  s.active = ReadSize("stats.active");
  s.resident = ReadSize("stats.resident");
  s.dirty = ReadSize("stats.arenas." ALL_ARENAS ".pdirty") * page;
  s.muzzy = ReadSize("stats.arenas." ALL_ARENAS ".pmuzzy") * page;
  return s;
}

int PurgeAll() { return mallctl("arena." ALL_ARENAS ".purge", nullptr, nullptr, nullptr, 0); }

std::string StatsJson() {
  const HeapStats h = ReadHeapStats();
  rusage ru{};
  ::getrusage(RUSAGE_SELF, &ru);
  const auto micros = [](const timeval& t) { return t.tv_sec * 1000000L + t.tv_usec; };
  std::ostringstream o;
  o << "{\"allocated\":" << h.allocated << ",\"active\":" << h.active
    << ",\"resident\":" << h.resident << ",\"dirty\":" << h.dirty << ",\"muzzy\":" << h.muzzy
    << ",\"cgroup_current\":" << CgroupValue("/sys/fs/cgroup/memory.current")
    << ",\"cgroup_max\":" << CgroupValue("/sys/fs/cgroup/memory.max")
    << ",\"anon\":" << CgroupStat("/sys/fs/cgroup/memory.stat", "anon")
    << ",\"inactive_file\":" << CgroupStat("/sys/fs/cgroup/memory.stat", "inactive_file")
    << ",\"oom_kill\":" << CgroupStat("/sys/fs/cgroup/memory.events", "oom_kill")
    << ",\"cpu_user_us\":" << micros(ru.ru_utime) << ",\"cpu_sys_us\":" << micros(ru.ru_stime)
    << ",\"minor_faults\":" << ru.ru_minflt << ",\"major_faults\":" << ru.ru_majflt << "}\n";
  return o.str();
}

}  // namespace burstd
