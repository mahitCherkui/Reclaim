// jemalloc access through a mallctl found at run time.
#pragma once

#include "protocol.h"

namespace reclaim {

class Jemalloc {
 public:
  using MallctlFn = int (*)(const char*, void*, size_t*, void*, size_t);

  // Looks for an exported mallctl or je_mallctl that answers like jemalloc 5.
  static Jemalloc Find();
  explicit Jemalloc(MallctlFn fn);

  bool available() const { return mallctl_ != nullptr; }
  void ReadStats(wire::Stats* out) const;
  // Returns 0 or an errno value.
  int Purge() const;

 private:
  MallctlFn mallctl_ = nullptr;
  uint64_t page_size_ = 0;
};

}  // namespace reclaim
