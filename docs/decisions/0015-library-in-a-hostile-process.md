# 0015: The library trusts nothing around it

## Context

`libreclaim.so` lives in a process that knows nothing of it. Reviews and tests found services that close every descriptor they see, fork, use up all descriptors, or purge for a second.

## Choice

- **Descriptors are checked by inode before each use.** A number alone may belong to the service by now. That costs one `fstat`.
- **A purge gets a thread of its own,** which exists only that long. Before, a burst during a purge was seen only afterwards.
- **A fork waits for a purge under way, for at most a second.** jemalloc marks an arena while purging it, and a child would inherit the mark and never purge again.
- **A cgroup file that cannot be read is an error.** Zero would look like a service that needs nothing.
- **Asking for the usage costs one small file** as long as it is below the mark, two for a service with much page cache.

## Limits

- A forked child counts memory it shares with its parent as its own, so the heap statistics of a forking service are too high. Usage itself comes from the cgroup and is right.
- If a purge takes longer than a second, the fork goes ahead, and the child may keep free pages that a purge cannot return.

## Alternatives

- **An `eventfd` instead of a pipe.** All of them share one inode, so a reused number would not be noticed.
- **A permanent purge thread.** It would show up in every service, for work that happens a few times an hour.
- **Purging from the sidecar.** Nothing outside the process can.
