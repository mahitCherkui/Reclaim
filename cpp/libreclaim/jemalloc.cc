#include "jemalloc.h"

#include <dlfcn.h>

#include <cerrno>
#include <cstdlib>

// MALLCTL_ARENAS_ALL in jemalloc 5: an index that addresses every arena.
#define ALL_ARENAS "4096"

namespace reclaim {
namespace {

uint64_t ReadSize(Jemalloc::MallctlFn fn, const char* name) {
  size_t value = 0;
  size_t len = sizeof(value);
  return fn(name, &value, &len, nullptr, 0) == 0 ? value : 0;
}

}  // namespace

Jemalloc Jemalloc::Find() {
  for (const char* name : {"mallctl", "je_mallctl"}) {
    if (void* sym = ::dlsym(RTLD_DEFAULT, name); sym != nullptr) {
      Jemalloc j(reinterpret_cast<MallctlFn>(sym));
      if (j.available()) return j;
    }
  }
  return Jemalloc(nullptr);
}

Jemalloc::Jemalloc(MallctlFn fn) {
  if (fn == nullptr) return;
  // The names and meanings used here are those of jemalloc 5. Version 4 purges differently.
  const char* version = nullptr;
  size_t size = sizeof(version);
  if (fn("version", &version, &size, nullptr, 0) != 0 || version == nullptr ||
      std::atoi(version) < 5) {
    return;
  }
  // jemalloc's page can be larger than the kernel's, so it must be asked for.
  page_size_ = ReadSize(fn, "arenas.page");
  // Statistics can be compiled out. Without them nothing useful can be reported.
  bool stats = false;
  size_t len = sizeof(stats);
  if (page_size_ == 0 || fn("config.stats", &stats, &len, nullptr, 0) != 0 || !stats) return;
  mallctl_ = fn;
}

void Jemalloc::ReadStats(wire::Stats* out) const {
  if (!available()) return;
  uint64_t epoch = 1;  // Statistics are cached until the epoch advances.
  size_t len = sizeof(epoch);
  mallctl_("epoch", &epoch, &len, &epoch, sizeof(epoch));
  out->allocated = ReadSize(mallctl_, "stats.allocated");
  out->active = ReadSize(mallctl_, "stats.active");
  out->resident = ReadSize(mallctl_, "stats.resident");
  out->dirty = ReadSize(mallctl_, "stats.arenas." ALL_ARENAS ".pdirty") * page_size_;
  out->muzzy = ReadSize(mallctl_, "stats.arenas." ALL_ARENAS ".pmuzzy") * page_size_;
}

int Jemalloc::Purge() const {
  if (!available()) return ENOTSUP;
  return mallctl_("arena." ALL_ARENAS ".purge", nullptr, nullptr, nullptr, 0);
}

}  // namespace reclaim
