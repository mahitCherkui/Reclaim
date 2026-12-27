# 0008: Attach with a command, not a webhook

## Context

Attaching Reclaim takes an init container, a sidecar, a variable and two volumes. By hand that is about 20 lines per workload and easy to get
subtly wrong: if the sidecar cannot open the library's socket, the pod runs normally and is just never managed.

## Choice

`reclaimctl inject` rewrites manifests before they are applied, from a file, a pipe or as a Helm post-renderer.

- It refuses what the operator would refuse later: no memory request, pod-level resources, a container that restarts on resize.
- One bad workload stops the whole output, so a pipe into `kubectl apply` never applies half of it.
- It picks the least intrusive way to share the socket: an existing `fsGroup`, then the service's own user, and only then a new `fsGroup`, with a note.
- It has no default image, because none is published.

## Alternatives

- **A mutating webhook.** Nothing to change in the pipeline, and it catches every pod. But it runs in the path of every pod creation. If it is down, pods either do not
  start or start without Reclaim unnoticed. It also needs certificates and wide permissions.
- **A Kustomize component.** Cannot find the container's user or extend an existing `LD_PRELOAD`.

## Tradeoff

- Each team has to put the command in its pipeline, and run it again to get a new sidecar version.
- YAML that it changes loses comments and key order.
- Only core workload kinds. Custom ones, such as Argo Rollouts, still need the manual way.
