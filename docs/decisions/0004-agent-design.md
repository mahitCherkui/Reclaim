# 0004: Agent design

**One socket per process.** `LD_PRELOAD` is inherited by every child in the container, and each process has its
own heap. Each process with jemalloc binds `<dir>/<pid>.sock`; the sidecar adds up reclaimable bytes and purges
all of them. cgroup numbers are container-wide and are read once. Tradeoff: a directory scan per call.

**The library never allocates in its loop.** It uses fixed buffers and raw system calls, so it does not disturb the
heap it measures or deadlock inside the host's allocator.

**After `fork()`** only the forking thread survives, so the child starts a new thread. That thread waits one second before
binding, which means a child that calls `exec()` at once never creates a socket.

**Two sampling costs.** `usage` reads one cgroup file and is cheap enough to poll at 20 Hz for growth. `stats`
refreshes jemalloc's epoch and is used only when planning a shrink.

**Fail towards more memory.** A pod that was shrunk but can no longer report demand cannot be grown in time.
If its agent stays unreachable, the operator stops shrinking and restores `maxMemory`. This departs from the plan's
"make no changes", which would leave the pod small and blind.

**Authentication.** gRPC uses mutual TLS. `Purge` is limited by a minimum interval and made idempotent by request ID.
