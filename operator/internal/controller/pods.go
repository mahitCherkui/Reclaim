package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	reclaimv1 "github.com/mahitCherkui/reclaim/operator/api/v1alpha1"
)

// patchTimeout is as long as an admission webhook may take unless told otherwise.
const patchTimeout = 10 * time.Second

func bytesQuantity(v int64) *resource.Quantity {
	return resource.NewQuantity(v, resource.BinarySI)
}

func findContainer(pod *corev1.Pod, name string) *corev1.Container {
	for i := range pod.Spec.Containers {
		if pod.Spec.Containers[i].Name == name {
			return &pod.Spec.Containers[i]
		}
	}
	return nil
}

func findStatus(pod *corev1.Pod, name string) *corev1.ContainerStatus {
	for i := range pod.Status.ContainerStatuses {
		if pod.Status.ContainerStatuses[i].Name == name {
			return &pod.Status.ContainerStatuses[i]
		}
	}
	return nil
}

// memoryOf returns the request and limit in bytes. As in Kubernetes, a missing request
// defaults to the limit. A missing limit is 0.
func memoryOf(r corev1.ResourceRequirements) (request, limit int64) {
	limit = r.Limits.Memory().Value()
	request = r.Requests.Memory().Value()
	if request == 0 {
		request = limit
	}
	return request, limit
}

// resizeState reports whether the kubelet has applied the spec, and if not, why.
// A successful patch only means the API server accepted it.
func resizeState(pod *corev1.Pod, c *corev1.Container) (applied, infeasible bool, problem string) {
	for _, cond := range pod.Status.Conditions {
		if cond.Status != corev1.ConditionTrue {
			continue
		}
		// What the kubelet said about an earlier size says nothing about this one.
		if cond.ObservedGeneration > 0 && cond.ObservedGeneration < pod.Generation {
			continue
		}
		switch cond.Type {
		case corev1.PodResizePending:
			problem = "Resize" + cond.Reason
			infeasible = cond.Reason == corev1.PodReasonInfeasible
		case corev1.PodResizeInProgress:
			if cond.Reason == corev1.PodReasonError && problem == "" {
				problem = "ResizeError"
			}
		}
	}
	st := findStatus(pod, c.Name)
	if st == nil || st.Resources == nil {
		return false, infeasible, problem
	}
	wantReq, wantLim := memoryOf(c.Resources)
	gotReq, gotLim := memoryOf(*st.Resources)
	return problem == "" && wantReq == gotReq && wantLim == gotLim, infeasible, problem
}

// qosAfter computes the QoS class the pod would have if one container's memory changed.
func qosAfter(pod *corev1.Pod, name string, request, limit int64) corev1.PodQOSClass {
	guaranteed, any := true, false
	for _, c := range slices.Concat(pod.Spec.InitContainers, pod.Spec.Containers) {
		cpuReq, cpuLim := c.Resources.Requests.Cpu().MilliValue(), c.Resources.Limits.Cpu().MilliValue()
		if cpuReq == 0 {
			cpuReq = cpuLim
		}
		memReq, memLim := memoryOf(c.Resources)
		if c.Name == name {
			memReq, memLim = request, limit
		}
		any = any || cpuReq+cpuLim+memReq+memLim > 0
		if cpuLim == 0 || memLim == 0 || cpuReq != cpuLim || memReq != memLim {
			guaranteed = false
		}
	}
	switch {
	case !any:
		return corev1.PodQOSBestEffort
	case guaranteed:
		return corev1.PodQOSGuaranteed
	default:
		return corev1.PodQOSBurstable
	}
}

// limitFor is the memory limit that goes with a request under the policy, for a container whose own limit
// is given.
func limitFor(spec *reclaimv1.ReclaimPolicySpec, request, own int64) int64 {
	if spec.LimitPolicy == reclaimv1.LimitFollow {
		return request
	}
	return own
}

// highest is the largest request the policy may set for a container whose own limit is given. Whoever
// writes a policy must not be able to raise what the pod's owner allowed.
func highest(spec *reclaimv1.ReclaimPolicySpec, own int64) int64 {
	if own > 0 {
		return min(spec.MaxMemory.Value(), own)
	}
	return spec.MaxMemory.Value()
}

// unsupported explains why a pod cannot be managed, or returns "". saved is what is known about it.
func unsupported(pod *corev1.Pod, spec *reclaimv1.ReclaimPolicySpec, saved *reclaimv1.PodState) (reason, message string) {
	c := findContainer(pod, spec.ContainerName)
	if c == nil {
		return "ContainerNotFound", fmt.Sprintf("the pod has no container named %q", spec.ContainerName)
	}
	for _, p := range c.ResizePolicy {
		if p.ResourceName == corev1.ResourceMemory && p.RestartPolicy != corev1.NotRequired {
			return "RestartRequired", "resizePolicy for memory must be NotRequired, or every resize would restart the container"
		}
	}
	if pod.Spec.Resources != nil {
		return "PodLevelResources", "pods with pod-level resources are not supported"
	}
	request, limit := memoryOf(c.Resources)
	if request == 0 {
		return "NoMemoryRequest", "the container has no memory request, so there is no reservation to lower"
	}
	own := limit
	if saved.LimitManaged && saved.OriginalLimit != nil {
		own = saved.OriginalLimit.Value()
	}
	if own == 0 && spec.LimitPolicy == reclaimv1.LimitFollow {
		return "NoMemoryLimit", "limitPolicy Follow would add a memory limit, which Kubernetes cannot remove again in place"
	}
	low, high := spec.MinMemory.Value(), highest(spec, own)
	if low > high {
		return "LimitBelowMinimum", "the container's memory limit is below the policy's minMemory"
	}
	now := qosAfter(pod, c.Name, request, limit)
	for _, size := range []int64{low, high} {
		if now != qosAfter(pod, c.Name, size, limitFor(spec, size, own)) {
			return "QoSWouldChange", fmt.Sprintf("a request of %s with limitPolicy %s would change the pod's QoS class from %s, which Kubernetes forbids", bytesQuantity(size), spec.LimitPolicy, now)
		}
	}
	return "", ""
}

type jsonOp struct {
	Op    string `json:"op"`
	Path  string `json:"path"`
	Value string `json:"value"`
}

// patchMemory changes one container's memory through the resize subresource. It fails with "invalid" if the
// container does not have the size that pod says, so it can never overwrite a change it has not seen. The
// resource version would do that too, but every status update by the kubelet changes it. limit 0 leaves the
// limit alone.
func patchMemory(ctx context.Context, c client.Client, pod *corev1.Pod, container string, request, limit int64) (*corev1.Pod, error) {
	i := slices.IndexFunc(pod.Spec.Containers, func(c corev1.Container) bool { return c.Name == container })
	if i < 0 {
		return nil, fmt.Errorf("no container %q", container)
	}
	at, has := fmt.Sprintf("/spec/containers/%d/", i), pod.Spec.Containers[i].Resources
	ops := []jsonOp{{"test", at + "name", container}, {"test", at + "resources/requests/memory", has.Requests.Memory().String()},
		{"replace", at + "resources/requests/memory", bytesQuantity(request).String()}}
	if limit > 0 {
		ops = append(ops, jsonOp{"test", at + "resources/limits/memory", has.Limits.Memory().String()},
			jsonOp{"replace", at + "resources/limits/memory", bytesQuantity(limit).String()})
	}
	raw, err := json.Marshal(ops)
	if err != nil {
		return nil, err
	}
	// Callers hold the pod's lock, and a slow admission webhook must not hold up everything else.
	ctx, cancel := context.WithTimeout(ctx, patchTimeout)
	defer cancel()
	out := pod.DeepCopy()
	err = c.SubResource("resize").Patch(ctx, out, client.RawPatch(types.JSONPatchType, raw))
	return out, err
}

// owner is the workload behind a pod: the Deployment for a ReplicaSet's pod.
func owner(pod *corev1.Pod) (kind, name string) {
	for _, o := range pod.OwnerReferences {
		if o.Controller != nil && *o.Controller {
			if hash := pod.Labels["rollouts-pod-template-hash"]; o.Kind == "ReplicaSet" && hash != "" { // Argo Rollouts
				return "Rollout", strings.TrimSuffix(o.Name, "-"+hash)
			}
			if hash := pod.Labels["pod-template-hash"]; o.Kind == "ReplicaSet" && hash != "" {
				return "Deployment", strings.TrimSuffix(o.Name, "-"+hash)
			}
			return o.Kind, o.Name
		}
	}
	return "", ""
}

// TrimPod drops fields the controller never reads before a pod enters the cache.
func TrimPod(obj any) (any, error) {
	pod, ok := obj.(*corev1.Pod)
	if !ok {
		return obj, nil
	}
	paused := pod.Annotations[pausedAnnotation]
	pod.ManagedFields, pod.Annotations = nil, nil
	if paused != "" {
		pod.Annotations = map[string]string{pausedAnnotation: paused}
	}
	pod.Spec.Volumes, pod.Spec.Affinity, pod.Spec.Tolerations = nil, nil, nil
	for _, cs := range [][]corev1.Container{pod.Spec.InitContainers, pod.Spec.Containers} {
		for i := range cs {
			c := &cs[i]
			*c = corev1.Container{Name: c.Name, Resources: c.Resources, ResizePolicy: c.ResizePolicy}
		}
	}
	return pod, nil
}
