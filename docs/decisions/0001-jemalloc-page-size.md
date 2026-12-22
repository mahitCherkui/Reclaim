# 0001: Convert jemalloc pages with `arenas.page`, never `sysconf`

**Context.** `stats.arenas.<i>.pdirty` and `pmuzzy` are counts of *jemalloc* pages.
On our arm64 build jemalloc uses 64 KiB pages while the kernel uses 4 KiB. The first
version of `burstd` multiplied by `sysconf(_SC_PAGESIZE)` and reported 24 MiB dirty
when a purge then freed about 355 MiB.

**Choice.** Read the page size from `mallctl("arenas.page")`.

**Tradeoff.** One more `mallctl` call. Without it, reclaimable memory is
under-reported 16x on arm64 and the operator would never act.
