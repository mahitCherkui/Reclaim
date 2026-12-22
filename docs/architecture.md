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
| `libreclaim.so` | C++20, no dependencies | Loaded with `LD_PRELOAD`. Reads jemalloc and cgroup statistics and purges on request | [cpp/libreclaim](../cpp/libreclaim) |
| `reclaim-agentd` | C++20, gRPC | One per pod. Adds up all processes, authenticates the operator, watches usage 20 times a second | [cpp/agentd](../cpp/agentd) |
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
  loop every sync period
    O->>A: GetStats
    A->>S: heap and cgroup numbers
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
  A-->>O: usage crossed the watermark (checked every 50 ms)
  O->>K: PATCH pods/resize, larger
```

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
