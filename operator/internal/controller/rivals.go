package controller

import (
	"context"
	"fmt"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	reclaimv1 "github.com/mahitCherkui/reclaim/operator/api/v1alpha1"
)

const rivalCacheTime = 30 * time.Second

var (
	vpaList = schema.GroupVersionKind{Group: "autoscaling.k8s.io", Version: "v1", Kind: "VerticalPodAutoscalerList"}
	hpaList = schema.GroupVersionKind{Group: "autoscaling", Version: "v2", Kind: "HorizontalPodAutoscalerList"}
)

// rival is another autoscaler that would work against this one.
type rival struct {
	kind, target    string // the workload it scales
	reason, message string
	touches         func(container string) bool
}

type rivalEntry struct {
	at     time.Time
	rivals []rival
}

// rivals lists the autoscalers of a namespace. Answers are cached, because this runs on every sync,
// and the VPA API may not even be installed.
//
// If they cannot be listed, it returns the last ones known and false. Nothing new is shrunk then, but pods
// that need memory still get it.
func (r *Reconciler) rivals(ctx context.Context, namespace string) ([]rival, bool) {
	r.mu.Lock()
	entry, ok := r.rivalsIn[namespace]
	r.mu.Unlock()
	if ok && r.Now().Sub(entry.at) < rivalCacheTime {
		return entry.rivals, true
	}
	var out []rival
	for _, kind := range []schema.GroupVersionKind{vpaList, hpaList} {
		list := &unstructured.UnstructuredList{}
		list.SetGroupVersionKind(kind)
		if err := r.List(ctx, list, client.InNamespace(namespace)); err != nil && !meta.IsNoMatchError(err) && !apierrors.IsNotFound(err) {
			log.FromContext(ctx).Error(err, "cannot list other autoscalers, so nothing shrinks", "kind", kind.Kind, "namespace", namespace)
			return entry.rivals, false
		}
		for _, item := range list.Items {
			if kind == vpaList {
				out = append(out, vpaRival(item))
			} else {
				out = append(out, hpaRival(item))
			}
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.rivalsIn[namespace] = rivalEntry{r.Now(), out}
	return out, true
}

func field(obj map[string]any, path ...string) string {
	s, _, _ := unstructured.NestedString(obj, path...)
	return s
}

// vpaRival describes a VerticalPodAutoscaler. It is in the way if it sets the container's memory.
func vpaRival(v unstructured.Unstructured) rival {
	policies, _, _ := unstructured.NestedSlice(v.Object, "spec", "resourcePolicy", "containerPolicies")
	return rival{
		kind: field(v.Object, "spec", "targetRef", "kind"), target: field(v.Object, "spec", "targetRef", "name"),
		reason: "ManagedByVPA", message: fmt.Sprintf("VerticalPodAutoscaler %q also resizes this pod", v.GetName()),
		touches: func(container string) bool {
			if field(v.Object, "spec", "updatePolicy", "updateMode") == "Off" {
				return false
			}
			touched := true
			for _, raw := range policies {
				p, _ := raw.(map[string]any)
				name := field(p, "containerName")
				if name != container && name != "*" {
					continue
				}
				resources, limited, _ := unstructured.NestedStringSlice(p, "controlledResources")
				memory := !limited
				for _, res := range resources {
					memory = memory || res == "memory"
				}
				touched = memory && field(p, "mode") != "Off"
				if name == container { // The container's own policy wins over "*".
					break
				}
			}
			return touched
		},
	}
}

// hpaRival describes a HorizontalPodAutoscaler. One that aims at a percentage of the memory request
// sees a smaller request as a higher load, and adds pods that take back what was saved.
func hpaRival(h unstructured.Unstructured) rival {
	metrics, _, _ := unstructured.NestedSlice(h.Object, "spec", "metrics")
	return rival{
		kind: field(h.Object, "spec", "scaleTargetRef", "kind"), target: field(h.Object, "spec", "scaleTargetRef", "name"),
		reason: "ConflictingHPA", message: fmt.Sprintf("HorizontalPodAutoscaler %q scales on memory utilization, which rises when the request falls; use an AverageValue target instead", h.GetName()),
		touches: func(container string) bool {
			for _, raw := range metrics {
				m, _ := raw.(map[string]any)
				source := map[string]string{"Resource": "resource", "ContainerResource": "containerResource"}[field(m, "type")]
				if source == "" || field(m, source, "name") != "memory" || field(m, source, "target", "type") != "Utilization" {
					continue
				}
				if c := field(m, source, "container"); c == "" || c == container {
					return true
				}
			}
			return false
		},
	}
}

// findBlockers returns a check for pods that something else already manages, and whether it is up to date.
func (r *Reconciler) findBlockers(ctx context.Context, p *reclaimv1.ReclaimPolicy) (func(*corev1.Pod) (string, string), bool, error) {
	var policies reclaimv1.ReclaimPolicyList
	if err := r.List(ctx, &policies, client.InNamespace(p.Namespace)); err != nil {
		return nil, false, err
	}
	rivals, sure := r.rivals(ctx, p.Namespace)
	// Pods that a policy has changed and not given back yet, by policy.
	held := map[string]string{}
	for i := range policies.Items {
		o := &policies.Items[i]
		for _, s := range o.Status.Pods {
			if s.OriginalRequest != nil && s.Phase != observing && (held[s.UID] == "" || o.Name == p.Name) {
				held[s.UID] = o.Name
			}
		}
	}
	return func(pod *corev1.Pod) (string, string) {
		kind, name := owner(pod)
		for _, v := range rivals {
			if v.target != "" && v.target == name && (v.kind == "" || kind == "" || v.kind == kind) && v.touches(p.Spec.ContainerName) {
				return v.reason, v.message
			}
		}
		for i := range policies.Items {
			// The oldest policy wins; names break ties. Both operators' views agree on this.
			o := &policies.Items[i]
			if o.Name == p.Name || !matches(o, pod) {
				continue
			}
			if o.CreationTimestamp.Before(&p.CreationTimestamp) || (o.CreationTimestamp.Equal(&p.CreationTimestamp) && o.Name < p.Name) {
				return "ConflictingPolicy", fmt.Sprintf("ReclaimPolicy %q already selects this pod", o.Name)
			}
		}
		// Taking the pod over now would record its present, changed size as the original one.
		if h := held[string(pod.UID)]; h != "" && h != p.Name {
			return "HandoverPending", fmt.Sprintf("ReclaimPolicy %q has yet to give this pod its original size back", h)
		}
		return "", ""
	}, sure, nil
}
