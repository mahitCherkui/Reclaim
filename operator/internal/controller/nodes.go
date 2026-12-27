package controller

import (
	"context"
	"slices"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	reclaimv1 "github.com/mahitCherkui/reclaim/operator/api/v1alpha1"
	"github.com/mahitCherkui/reclaim/operator/internal/policy"
)

// nodeSavings limits how much memory all policies together free on one node.
//
// The scheduler admits a pod while the requests on a node fit into what the node can give
// (its allocatable memory, A). If the original requests exceed the current ones by at most L, the
// original requests of all pods on the node add up to at most A+L, however many pods move in.
// So L bounds what can be missing when every pod needs its original size at the same time.
type nodeSavings struct {
	mu     sync.Mutex
	pods   map[types.UID]podSaving
	seeded bool
	loads  map[string]*policy.JointPeak // what the managed pods of each node use together
	users  map[types.UID]nodeUser       // where each of them runs
}

// use records what a pod needs now, for limits that follow the joint use of a node.
func (n *nodeSavings) use(node string, uid types.UID, policyKey types.NamespacedName, original, need int64, horizon time.Duration, now time.Time) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.loads == nil {
		n.loads, n.users = map[string]*policy.JointPeak{}, map[types.UID]nodeUser{}
	}
	if n.loads[node] == nil {
		n.loads[node] = policy.NewJointPeak(horizon, now)
	}
	n.users[uid] = nodeUser{node, policyKey}
	n.loads[node].Set(now, string(uid), need, original)
}

// spare is what the pods of a node were never seen to use together.
func (n *nodeSavings) spare(node string, now time.Time) int64 {
	n.mu.Lock()
	defer n.mu.Unlock()
	if l := n.loads[node]; l != nil {
		return l.Spare(now)
	}
	return 0
}

type nodeUser struct {
	node   string
	policy types.NamespacedName
}

type podSaving struct {
	node   string
	policy types.NamespacedName
	bytes  int64 // original minus current request, or minus the target of a shrink under way
}

// set records what is freed on a pod's node.
func (n *nodeSavings) set(uid types.UID, s podSaving) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.put(uid, s)
}

func (n *nodeSavings) put(uid types.UID, s podSaving) {
	if n.pods == nil {
		n.pods = map[types.UID]podSaving{}
	}
	if s.bytes <= 0 {
		delete(n.pods, uid)
		return
	}
	n.pods[uid] = s
}

// claim reserves up to s.bytes for a pod and returns how much it may free. Reserving at once keeps
// two pods from taking the same room.
func (n *nodeSavings) claim(uid types.UID, s podSaving, limit int64) int64 {
	n.mu.Lock()
	defer n.mu.Unlock()
	left := limit
	for other, o := range n.pods {
		if other != uid && o.node == s.node {
			left -= o.bytes
		}
	}
	has := n.pods[uid].bytes
	granted := max(0, min(s.bytes, left))
	s.bytes = max(granted, has) // The caller corrects this once it has decided.
	n.put(uid, s)
	return granted
}

// keepOnly forgets the pods that a policy no longer manages.
func (n *nodeSavings) keepOnly(key types.NamespacedName, keep map[types.UID]bool) {
	n.mu.Lock()
	defer n.mu.Unlock()
	for uid, s := range n.pods {
		if s.policy == key && !keep[uid] {
			delete(n.pods, uid)
		}
	}
	for uid, u := range n.users {
		if u.policy == key && !keep[uid] {
			delete(n.users, uid)
			if l := n.loads[u.node]; l != nil {
				l.Remove(string(uid))
				if l.Empty() { // The node may be gone.
					delete(n.loads, u.node)
				}
			}
		}
	}
}

// seed restores the savings of all policies from their status, so that a new operator does not
// spend the same room again before it has seen every policy.
func (n *nodeSavings) seed(ctx context.Context, c client.Client) error {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.seeded {
		return nil
	}
	var policies reclaimv1.ReclaimPolicyList
	if err := c.List(ctx, &policies); err != nil {
		return err
	}
	for i := range policies.Items {
		p := &policies.Items[i]
		for _, s := range p.Status.Pods {
			if s.OriginalRequest == nil {
				continue
			}
			var pod corev1.Pod
			if err := c.Get(ctx, types.NamespacedName{Namespace: p.Namespace, Name: s.Name}, &pod); client.IgnoreNotFound(err) != nil {
				return err
			}
			container := findContainer(&pod, p.Spec.ContainerName)
			if _, known := n.pods[types.UID(s.UID)]; known || container == nil || string(pod.UID) != s.UID || pod.Status.Phase != corev1.PodRunning {
				continue
			}
			request, _ := memoryOf(container.Resources)
			n.put(pod.UID, podSaving{pod.Spec.NodeName, client.ObjectKeyFromObject(p), s.OriginalRequest.Value() - request})
		}
	}
	n.seeded = true
	return nil
}

// saving is what this pod frees on its node now. Callers hold mu.
func (t *tracker) saving() podSaving {
	request, _ := t.memory()
	if t.state.Shrinking() {
		request = min(request, t.state.Target)
	}
	return podSaving{t.pod.Spec.NodeName, t.policy, t.origReq - request}
}

// withinNode raises a target until it fits what may still be freed on the pod's node. If the node
// cannot be read, nothing more is freed. Callers hold mu.
func (t *tracker) withinNode(ctx context.Context, target int64) int64 {
	percent := t.r.MaxNodeSavingsPercent
	if percent <= 0 || target >= t.origReq {
		return target
	}
	request, _ := t.memory()
	var node corev1.Node
	err := t.r.Get(ctx, types.NamespacedName{Name: t.pod.Spec.NodeName}, &node)
	if err == nil {
		err = t.r.savings.seed(ctx, t.r.Client)
	}
	if err != nil {
		log.FromContext(ctx).Error(err, "cannot tell how much may be freed on the node, so nothing more is", "node", t.pod.Spec.NodeName)
		return max(target, request)
	}
	for _, c := range node.Status.Conditions {
		if c.Type == corev1.NodeMemoryPressure && c.Status == corev1.ConditionTrue {
			t.waits = "NodeUnderPressure" // The kubelet picks whom to evict by use above the request.
			return max(target, request)
		}
	}
	want := t.saving()
	want.bytes = t.origReq - target
	one := node.Status.Allocatable.Memory().Value() / 100
	limit := one * percent
	if ceiling := t.r.NodeSavingsCeilingPercent; ceiling > 0 {
		// Never below the fixed limit, which was accepted without knowing anything about the pods.
		limit = max(limit, min(t.r.savings.spare(t.pod.Spec.NodeName, t.r.Now()), one*ceiling))
	}
	return t.origReq - t.r.savings.claim(t.pod.UID, want, limit)
}

// noteUse tells the node what this pod needs now. One that does not answer counts in full. Callers hold mu.
func (t *tracker) noteUse(now time.Time) {
	if t.r.NodeSavingsCeilingPercent <= 0 {
		return
	}
	need := t.used // With what a purge could free: until there is one, nobody else can have it.
	if now.Sub(t.lastSeen) > t.spec.AgentTimeout.Duration {
		need = t.origReq
	}
	t.r.savings.use(t.pod.Spec.NodeName, t.pod.UID, t.policy, t.origReq, need, t.r.NodeHistory, now)
}

// TrimNode keeps only what withinNode reads. Nodes list every image they hold.
func TrimNode(obj any) (any, error) {
	node, ok := obj.(*corev1.Node)
	if !ok {
		return obj, nil
	}
	node.ManagedFields, node.Annotations, node.Labels = nil, nil, nil
	node.Spec, node.Status = corev1.NodeSpec{}, corev1.NodeStatus{Allocatable: node.Status.Allocatable, Conditions: slices.DeleteFunc(node.Status.Conditions,
		func(c corev1.NodeCondition) bool { return c.Type != corev1.NodeMemoryPressure })}
	return node, nil
}
