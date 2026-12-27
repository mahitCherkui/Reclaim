# Security

## Trust boundaries

| From | To | Protection |
|---|---|---|
| Operator | Agent | Mutual TLS 1.3. The agent also requires the certificate name `reclaim-operator` |
| Anything else in the cluster | Agent | Refused. Other agents hold certificates of the same CA, and are refused by name |
| Sidecar | Library | Unix socket in a pod-local volume, mode 0660 |
| Operator | API server | Service account with the permissions below |

**What an attacker gains.** With the operator's key: reading memory statistics and calling purge, at most once every 5 seconds per pod. A
purge costs CPU and page faults but loses no data. With a pod's own agent key: the ability to pose as another agent and report false
numbers. The operator would then size that pod wrongly, but only between `minMemory` and `maxMemory`. With the limit per node that learns, false numbers can also make the operator free too much on that pod's node. With the operator's service account:
changing CPU and memory of any pod it can see. It cannot change images, commands or anything else.

**Who may write a ReclaimPolicy's status** can also claim a false original size, so treat `reclaimpolicies/status` like `pods/resize`. People who write policies need neither.

**Who may create a ReclaimPolicy can resize every pod in that namespace,** within those pods' original limits, without any right to `pods/resize`. Give that right to the same people
who may change the workloads. With `prometheusURL` set they can also learn single numbers from that Prometheus, by trying queries in a `guard`, and heavy queries load it.

A service can also lie about its own usage through its own library. That only affects its own size, within the policy's bounds.

## Permissions

The operator can read pods, patch `pods/resize`, read and update ReclaimPolicies, list VPAs and HPAs, and write events. It cannot read secrets
or create pods. Reading pods shows everything in their specs, including environment variables with plain values. Set `watchNamespace` to use a namespaced Role instead of a ClusterRole.
It may also read nodes, which always takes a ClusterRole. `maxNodeSavingsPercent: 0` removes that permission together with the limit.

## Hardening

- Operator: `scratch` image, user 65532, read-only file system, no capabilities, default seccomp profile.
- Sidecar: `debian:trixie-slim` with `libgrpc++`, same restrictions. The example pod meets the *restricted* Pod Security Standard.
- The library uses fixed-size messages, checks every length, accepts at most 8 clients and never allocates in its loop. It checks that a file descriptor is still its own before each use, since some services close all they find. The
  protocol parser is fuzzed, and all C++ tests run under AddressSanitizer, UndefinedBehaviorSanitizer and ThreadSanitizer.
- The service mounts the library read-only from a volume of its own, so a compromised service cannot replace it for the next container start.
- Metrics are plain HTTP and hold namespace, policy and pod names. Limit access with a NetworkPolicy if that matters to you.

## Things to know

- `LD_PRELOAD` puts our code into your process. A crash there is a crash of your service. This is the main reason the library is small.
- The chart's certificates last 10 years by default and are kept in Secrets, including the CA key in the operator's namespace. Use
  your own CA with `agentTLS.generate=false` if your policy requires shorter lifetimes. Operator and sidecar both
  notice new files within about a minute after Kubernetes updated them, without a restart. Open connections go on with the old ones, so replacing a stolen certificate only helps after operator and sidecars were restarted. If one breaks while only one side has the new files, the two cannot talk, and the pod gets its original size back after `agentTimeout`.
- Go dependencies are scanned with `govulncheck` in CI. CI actions are pinned by commit. Base images are pinned by digest. Container images are not scanned yet, nothing is signed, and nobody outside the project has reviewed its security.

## Reporting a problem

Please use GitHub's private vulnerability reporting on this repository, not a public issue.
