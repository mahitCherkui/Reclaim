# Architecture

Reclaim has three parts.

```mermaid
flowchart LR
  subgraph pod[Your pod]
    subgraph app[Your container]
      svc[C++ service + jemalloc] --- lib[libreclaim.so]
    end
    lib <-->|Unix socket| agentd[reclaim-agentd sidecar]
  end
  op[reclaim-operator] <-->|gRPC, mutual TLS| agentd
  op -->|pods/resize| api[Kubernetes API server]
  api --> kubelet -->|cgroup| app
  policy[ReclaimPolicy] --> op
  op -->|metrics| prom[Prometheus] --> graf[Grafana]
```

| Part | Language | Job | Code |
|---|---|---|---|
| `libreclaim.so` | C++20, no dependencies | Loaded with `LD_PRELOAD`. Reads jemalloc and cgroup statistics, watches usage and purges on request. One thread, and a second one only while it purges | [cpp/libreclaim](../cpp/libreclaim) |
| `reclaim-agentd` | C++20, gRPC | One per pod. Adds up all processes, authenticates the operator, passes on a crossed watermark | [cpp/agentd](../cpp/agentd) |
| `reclaim-operator` | Go, controller-runtime | Decides sizes, runs the state machine, resizes pods, keeps state in the policy's status | [operator](../operator) |

The library must run inside the service because only code in that process can call its allocator. It reads the
container's own cgroup, which the sidecar cannot see. Everything that needs a network or gRPC stays out of your process.

## Shrinking

```mermaid
sequenceDiagram
  participant O as Operator
  participant A as Agent
  participant S as Service
  participant K as API server / kubelet
  loop every second
    S->>A: heap and cgroup numbers
    A-->>O: the same, on an open stream
  end
  Note over O: window full, cooldown over,<br/>target at least 10% lower
  O->>A: Purge(request_id)
  A->>S: arena.<all>.purge
  O->>A: GetStats
  Note over O: usage really below the target?
  O->>K: PATCH pods/resize
  K-->>O: status shows it applied
  Note over O: cooldown
```

If the purge fails, usage stays high, or the kubelet has not applied the resize in time, the operator returns the
pod to its previous size and waits. The wait doubles with each failure, from 10 seconds to 10 minutes.

## Growing

```mermaid
sequenceDiagram
  participant S as Service
  participant A as Agent
  participant O as Operator
  participant K as API server / kubelet
  O->>A: WatchPressure(watermark = 80% of the request)
  S->>S: burst
  A-->>O: usage crossed the watermark (checked every 250 ms, 50 ms with Follow)
  O->>K: PATCH pods/resize, larger
```

The library checks in its own thread. It sends one reading a second, and one more the moment usage crosses the watermark. Nobody asks it for
readings, because [waking threads up costs more than reading](decisions/0006-cheaper-watching-and-tighter-growth.md).

Growth is accepted in every phase, interrupts a shrink, and does not wait for the sync period or for a shrink slot.

## State machine

```mermaid
stateDiagram-v2
  [*] --> Stable
  Stable --> Purging: worth shrinking
  Purging --> Verifying
  Verifying --> Resizing: usage fits
  Resizing --> Cooldown: applied
  Cooldown --> Stable
  Purging --> Backoff: failed
  Verifying --> Backoff: usage too high
  Resizing --> Backoff: not applied, undone
  Backoff --> Stable
  Stable --> Resizing: grow (from any phase)
```

It is a pure function ([machine.go](../operator/internal/machine/machine.go)): state and event in, new state and at
most one action out. That makes it easy to test with random event sequences.

## State and restarts

The operator keeps nothing it cannot rebuild. Phase, target, previous size and **original size** live in the
policy's status. The original size is saved *before* the first change, so a crash cannot lose what to restore. Usage history
is in memory only: after a restart the operator observes for one full window before it shrinks anything, but it grows at once.

## What is guaranteed, and what is not

| Situation | Behaviour |
|---|---|
| Two operators run | Only the holder of the lease acts. One that cannot renew it exits |
| An old leader wakes up after a long pause | Its status writes fail on the resource version. Each resize names the memory it expects to find, and the API server refuses it if that is wrong. [Why](decisions/0014-fenced-resizes.md) |
| The original size | Is saved in the status before the first change, and kept until the kubelet has given it back |
| A purge is sent twice | The request has an ID. The agent remembers the last 64 and returns the first result |
| A resize is sent twice | It sets an absolute size, so the second changes nothing |
| Kubernetes accepts a resize but cannot apply it | A shrink is undone after `resizeTimeout`, also if the operator that asked for it is gone. A growth stays requested and is reported as blocked |
| The API server is away | Pods keep their size. With `Fixed` they can use memory up to their limit anyway. With `Follow` they cannot grow |
| Repeated failures | The wait doubles from 10 s to 10 min. Streams to agents reconnect after 0.5 s to 30 s, connections within 5 s |
| The node dies | New pods start from their own spec, at the original size |

**Assumed:** the cgroup numbers are right, clocks advance at normal speed, and only one controller resizes a container's memory. An outside resize is accepted once and
taken over from there; two controllers that keep resizing are not detected.

**Not guaranteed:** that memory freed on a node is still free when it is needed again. That is the price of overcommitting. The [limit per node](configuration.md#limit-per-node) bounds it, and nothing removes it.
