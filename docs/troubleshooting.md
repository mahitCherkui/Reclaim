# Troubleshooting

Start with the policy. Every pod has a phase, a reason and often a message.

```bash
kubectl get reclaimpolicy NAME -o yaml
```

```bash
kubectl get events --field-selector reportingComponent=reclaim-operator
```

| What you see | Cause | What to do |
|---|---|---|
| `the agent does not answer` | Sidecar missing or not ready, library not loaded, no jemalloc, wrong certificate, or a NetworkPolicy blocks port 9443 | Check the sidecar's logs, then the next section |
| `Refused` / `QoSWouldChange` | A Guaranteed pod with `Fixed` | Use `limitPolicy: Follow` |
| `Refused` / `RestartRequired` | `resizePolicy` for memory is `RestartContainer` | Set it to `NotRequired` |
| `Refused` / `ManagedByVPA` | A VPA with a mode other than `Off` targets the workload | Pick one of the two |
| `Refused` / `ConflictingPolicy` | An older policy selects the pod | Narrow one selector |
| `Refused` / `PodLevelResources` | The pod sets `spec.resources` | Not supported |
| `Backoff` / `UsageAboveTarget` | The purge freed too little: fragmentation, or page cache under `Follow` | Normal. It tries again later with a longer wait |
| `Backoff` / `ResizeTimeout`, `ResizeError` | The kubelet did not apply a smaller limit, usually because usage rose again | Normal if rare. If constant, raise `headroomPercent` |
| `GrowthBlocked` is true | The node has no room for the larger request | Free the node. With `Fixed` the pod can still use memory up to its limit |
| Never shrinks, phase `Stable` | The window still remembers a peak, or the saving is below `minShrinkPercent` | Compare `target` with `request` |
| Shrinks more and more rarely | Oscillation protection: `regrowths` in the status is above 0 | Raise `window` or `minMemory` |

## Is the library loaded?

The socket directory should hold one socket per process with jemalloc:

```bash
kubectl exec POD -c reclaim-agent -- ls -l /run/reclaim
```

No socket means one of these: `LD_PRELOAD` has a wrong path, the binary is static, the image uses musl, jemalloc is missing, or
its symbols are not exported. `Permission denied` in the sidecar's log means the containers share neither a user nor an `fsGroup`.

## Ask the agent directly

`reclaimctl` is in the operator image. It needs the operator's certificate.

```bash
go run ./operator/cmd/reclaimctl -addr localhost:9443 -tls-dir ./certs stats
```

Commands: `stats`, `purge`, `watch [MiB]`.
