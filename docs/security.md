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
numbers. The operator would then size that pod wrongly, but only between `minMemory` and `maxMemory`. With the operator's service account:
changing CPU and memory of any pod it can see. It cannot change images, commands or anything else.

A service can also lie about its own usage through its own library. That only affects its own size, within the policy's bounds.

## Permissions

The operator can read pods, patch `pods/resize`, read and update ReclaimPolicies, list VPAs and write events. It cannot read secrets
or create pods. Set `watchNamespace` to use a namespaced Role instead of a ClusterRole.

## Hardening

- Operator: `scratch` image, user 65532, read-only file system, no capabilities, default seccomp profile.
- Sidecar: `debian:trixie-slim` with `libgrpc++`, same restrictions. The example pod meets the *restricted* Pod Security Standard.
- The library uses fixed-size messages, checks every length, accepts at most 4 clients and never allocates in its loop. The
  protocol parser is fuzzed, and all C++ tests run under AddressSanitizer, UndefinedBehaviorSanitizer and ThreadSanitizer.
- Metrics are plain HTTP and hold namespace, policy and pod names. Limit access with a NetworkPolicy if that matters to you.

## Things to know

- `LD_PRELOAD` puts our code into your process. A crash there is a crash of your service. This is the main reason the library is small.
- The chart's certificates last 10 years by default and are kept in Secrets, including the CA key in the operator's namespace. Use
  your own CA with `agentTLS.generate=false` if your policy requires shorter lifetimes. The operator reads new files for each new
  connection. The sidecar reads them at start, so restart pods after a rotation.
- Go dependencies are scanned with `govulncheck` in CI. Container images are not scanned yet.

## Reporting a problem

Please use GitHub's private vulnerability reporting on this repository, not a public issue.
