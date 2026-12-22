#!/usr/bin/env bash
# Phase 0 check: resize a pod's memory up and down in place, with no restart.
set -euo pipefail
cd "$(dirname "$0")/.."
source versions.env
K="kubectl --context kind-${CLUSTER_NAME}"
$K delete pod resize-sample --ignore-not-found --wait >/dev/null
$K apply -f deploy/kind/resize-sample.yaml
$K wait --for=condition=Ready pod/resize-sample --timeout=120s
for size in 256Mi 64Mi; do
  $K patch pod resize-sample --subresource resize --patch \
    "{\"spec\":{\"containers\":[{\"name\":\"app\",\"resources\":{\"requests\":{\"memory\":\"$size\"},\"limits\":{\"memory\":\"$size\"}}}]}}"
  $K wait pod/resize-sample --timeout=90s \
    --for=jsonpath='{.status.containerStatuses[0].resources.limits.memory}'="$size"
  echo "applied $size, restarts=$($K get pod resize-sample -o jsonpath='{.status.containerStatuses[0].restartCount}')"
done
restarts=$($K get pod resize-sample -o jsonpath='{.status.containerStatuses[0].restartCount}')
$K delete pod resize-sample --wait=false >/dev/null
[ "$restarts" = 0 ] && echo "PASS: resized both ways with 0 restarts"
