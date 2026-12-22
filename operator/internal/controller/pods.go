package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	reclaimv1 "github.com/mahitCherkui/reclaim/operator/api/v1alpha1"
)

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

// limitFor is the memory limit that goes with a request under the policy.
func limitFor(spec *reclaimv1.ReclaimPolicySpec, request int64) int64 {
	if spec.LimitPolicy == reclaimv1.LimitFollow {
		return request
	}
	return spec.MaxMemory.Value()
}

// unsupported explains why a pod cannot be managed, or returns "".
func unsupported(pod *corev1.Pod, spec *reclaimv1.ReclaimPolicySpec) (reason, message string) {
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
	low := spec.MinMemory.Value()
	if now := qosAfter(pod, c.Name, request, limit); now != qosAfter(pod, c.Name, low, limitFor(spec, low)) {
		return "QoSWouldChange", fmt.Sprintf("limitPolicy %s would change the pod's QoS class from %s, which Kubernetes forbids", spec.LimitPolicy, now)
	}
	return "", ""
}

// patchMemory changes one container's memory through the resize subresource. With
// optimistic set, it fails if the pod changed since it was read.
func patchMemory(ctx context.Context, c client.Client, pod *corev1.Pod, container string, request, limit int64, optimistic bool) (*corev1.Pod, error) {
	resources := map[string]any{"requests": map[string]string{"memory": bytesQuantity(request).String()}}
	if limit > 0 {
		resources["limits"] = map[string]string{"memory": bytesQuantity(limit).String()}
	}
	body := map[string]any{"spec": map[string]any{"containers": []any{map[string]any{"name": container, "resources": resources}}}}
	if optimistic {
		body["metadata"] = map[string]any{"resourceVersion": pod.ResourceVersion}
	}
	raw, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	out := pod.DeepCopy()
	err = c.SubResource("resize").Patch(ctx, out, client.RawPatch(types.StrategicMergePatchType, raw))
	return out, err
}

// ownerName is the workload behind a pod: the Deployment for a ReplicaSet's pod.
func ownerName(pod *corev1.Pod) string {
	for _, o := range pod.OwnerReferences {
		if o.Controller != nil && *o.Controller {
			if hash := pod.Labels["pod-template-hash"]; o.Kind == "ReplicaSet" && hash != "" {
				return strings.TrimSuffix(o.Name, "-"+hash)
			}
			return o.Name
		}
	}
	return ""
}

// TrimPod drops fields the controller never reads before a pod enters the cache.
func TrimPod(obj any) (any, error) {
	pod, ok := obj.(*corev1.Pod)
	if !ok {
		return obj, nil
	}
	pod.ManagedFields, pod.Annotations = nil, nil
	pod.Spec.Volumes, pod.Spec.Affinity, pod.Spec.Tolerations = nil, nil, nil
	for _, cs := range [][]corev1.Container{pod.Spec.InitContainers, pod.Spec.Containers} {
		for i := range cs {
			c := &cs[i]
			*c = corev1.Container{Name: c.Name, Resources: c.Resources, ResizePolicy: c.ResizePolicy}
		}
	}
	return pod, nil
}
