# 0014: Every resize names what it expects to find

## Context

Shrinks used to carry the pod's version, growths nothing. Reviewers showed three ways in which that went wrong:

- An old leader that woke up could "grow" a pod to a size below its present one.
- A shrink refused because of a version conflict was undone at once, which could overwrite the change that caused the conflict.
- Giving memory back counted as done when the API server had accepted it. On a full node the kubelet then deferred it, the policy was gone, and the pod stayed small.

## Choice

- A resize is a JSON Patch that first tests the container's name and its present memory. The API server applies all of it or nothing. If the test fails, the operator reads the pod
  itself, not its cache, and decides anew.
- The container's limit is only sent with `limitPolicy: Follow`, or if Reclaim changed it before. With `Fixed` a limit that somebody edits stays as it is.
- The original size is saved in the policy's status before the first change.
- Giving memory back is done when the kubelet has applied it. Until then the pod is `Restoring`. Deletion of a policy still gives up after a minute, with an event.
- A smaller size that was requested but never applied is taken back after `resizeTimeout`, also by an operator that knows nothing of it.

## Tradeoff

Each growth can fail once more and needs a second read. An unrelated change to the pod no longer gets in the way, because only the memory is compared and not
the pod's version.

## Alternatives

- **The pod's version in every patch.** Every change of its status would refuse a growth, in the moment when it matters.
- **Server-side apply.** Its conflicts are about who owns a field, not about its value.
- **A fencing token from the lease.** Nothing in Kubernetes would check it.
