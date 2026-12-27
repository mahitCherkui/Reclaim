package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	reclaimv1 "github.com/mahitCherkui/reclaim/operator/api/v1alpha1"
	"github.com/mahitCherkui/reclaim/operator/internal/agent"
	"github.com/mahitCherkui/reclaim/operator/internal/policy"
)

const mib = int64(1 << 20)

// fakeAgent is a container whose usage the test controls.
type fakeAgent struct {
	mu           sync.Mutex
	live, dirty  int64
	file, swap   int64 // page cache, and memory that was swapped out
	active       int64 // page cache that the kernel lists as used
	down         bool
	purgeErr     error
	purgeErrOnce bool
	purges       []string
	cost         time.Duration // of each purge, for a service that uses one core
	watchers     map[chan agent.Event]int64
	wants        map[chan agent.Event]agent.Watch
	interval     time.Duration // of the newest watch
	reads        int           // calls of Stats
}

func (a *fakeAgent) set(f func()) {
	a.mu.Lock()
	defer a.mu.Unlock()
	f()
}

func (a *fakeAgent) Stats(context.Context) (agent.Stats, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.reads++
	if a.down {
		return agent.Stats{}, errors.New("down")
	}
	return agent.Stats{Swap: a.swap, Usage: policy.Usage{Current: a.live + a.dirty + a.file + a.active, InactiveFile: a.file, ActiveFile: a.active, Reclaimable: a.dirty, Allocated: a.live}}, nil
}

func (a *fakeAgent) Purge(_ context.Context, id string) (agent.PurgeResult, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.down {
		return agent.PurgeResult{}, errors.New("down")
	}
	a.purges = append(a.purges, id)
	if err := a.purgeErr; err != nil {
		if a.purgeErrOnce {
			a.purgeErr = nil
		}
		return agent.PurgeResult{}, err
	}
	r := agent.PurgeResult{Before: a.live + a.dirty, After: a.live, Duration: time.Millisecond,
		Cost: a.cost, ServiceCPU: time.Minute, Elapsed: time.Minute}
	a.dirty = 0
	return r, nil
}

func (a *fakeAgent) Watch(ctx context.Context, w agent.Watch, onEvent func(agent.Event)) error {
	ch := make(chan agent.Event, 16)
	a.mu.Lock()
	if a.down {
		a.mu.Unlock()
		return errors.New("down")
	}
	a.watchers[ch], a.wants[ch], a.interval = w.Watermark, w, w.Interval
	a.mu.Unlock()
	defer a.set(func() { delete(a.watchers, ch); delete(a.wants, ch) })
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case e := <-ch:
			onEvent(e)
		}
	}
}

func (a *fakeAgent) Close() error { return nil }

// beat sends every watcher a heartbeat.
func (a *fakeAgent) beat() {
	a.mu.Lock()
	defer a.mu.Unlock()
	for ch := range a.watchers {
		ch <- agent.Event{Current: a.live + a.dirty, Heap: &policy.Usage{Current: a.live + a.dirty, Reclaimable: a.dirty, Allocated: a.live}}
	}
}

// burst sets live memory and notifies watchers whose watermark is crossed.
func (a *fakeAgent) burst(live int64) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.live = live
	for ch, mark := range a.watchers {
		if mark > 0 && live >= mark {
			ch <- agent.Event{Current: live, Above: true}
		}
	}
}

type harness struct {
	oldCRD bool
	*testing.T
	ctx      context.Context
	c        client.Client
	r        *Reconciler
	mu       sync.Mutex
	now      time.Time
	agents   map[string]*fakeAgent
	patches  []string // "pod request limit" in MiB
	patchErr error
	listErr  error                                  // of other autoscalers
	refuse   func(pod string) error                 // like patchErr, for some pods
	rivals   map[string][]unstructured.Unstructured // by the kind of the list
	recorder *events.FakeRecorder
	cancel   context.CancelFunc
}

func (h *harness) clock() time.Time {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.now
}

func (h *harness) advance(d time.Duration) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.now = h.now.Add(d)
}

func testScheme(t *testing.T) *runtime.Scheme {
	s := runtime.NewScheme()
	if err := errors.Join(clientgoscheme.AddToScheme(s), reclaimv1.AddToScheme(s)); err != nil {
		t.Fatal(err)
	}
	return s
}

func newHarness(t *testing.T, objs ...client.Object) *harness {
	h := &harness{T: t, now: time.Unix(1_700_000_000, 0), agents: map[string]*fakeAgent{}}
	h.c = fake.NewClientBuilder().WithScheme(testScheme(t)).WithObjects(objs...).
		WithStatusSubresource(&reclaimv1.ReclaimPolicy{}, &corev1.Pod{}).
		WithInterceptorFuncs(interceptor.Funcs{
			SubResourcePatch: h.resize,
			SubResourceUpdate: func(ctx context.Context, c client.Client, sub string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
				if p, ok := obj.(*reclaimv1.ReclaimPolicy); ok && h.oldCRD { // As the API server does with a field that the CRD does not know.
					for i := range p.Status.Pods {
						p.Status.Pods[i].LimitManaged = false
					}
				}
				return c.SubResource(sub).Update(ctx, obj, opts...)
			},
			List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
				if g := list.GetObjectKind().GroupVersionKind(); g == vpaList || g == hpaList {
					if h.listErr != nil {
						return h.listErr
					}
					list.(*unstructured.UnstructuredList).Items = h.rivals[g.Kind]
					return nil
				}
				return c.List(ctx, list, opts...)
			},
		}).Build()
	h.startOperator()
	t.Cleanup(func() { h.cancel() })
	return h
}

// startOperator replaces the operator with a new one that remembers nothing.
func (h *harness) startOperator() {
	if h.cancel != nil {
		h.cancel()
	}
	h.ctx, h.cancel = context.WithCancel(context.Background())
	h.recorder = events.NewFakeRecorder(1000)
	h.r = &Reconciler{Client: h.c, Live: h.c, Recorder: h.recorder, Now: h.clock, SyncPeriod: time.Second, Lifetime: h.ctx,
		Dial: func(addr string) (agent.Client, error) {
			if a := h.agents[addr]; a != nil {
				return a, nil
			}
			return nil, errors.New("no route")
		}}
}

// resize plays the API server: it changes the spec and the generation, but applies nothing.
func (h *harness) resize(ctx context.Context, c client.Client, sub string, obj client.Object, patch client.Patch, _ ...client.SubResourcePatchOption) error {
	if sub != "resize" {
		return fmt.Errorf("unexpected subresource %q", sub)
	}
	h.mu.Lock()
	err, refuse := h.patchErr, h.refuse
	h.mu.Unlock()
	if err == nil && refuse != nil {
		err = refuse(obj.GetName())
	}
	if err != nil {
		return err
	}
	raw, err := patch.Data(obj)
	if err != nil {
		return err
	}
	var ops []jsonOp
	if err := json.Unmarshal(raw, &ops); err != nil {
		return err
	}
	pod := &corev1.Pod{}
	if err := c.Get(ctx, client.ObjectKeyFromObject(obj), pod); err != nil {
		return err
	}
	invalid := func(why string) error {
		return apierrors.NewGenericServerResponse(http.StatusUnprocessableEntity, "patch", schema.GroupResource{Resource: "pods"}, pod.Name, why, 0, false)
	}
	ct := &pod.Spec.Containers[0]
	for _, op := range ops {
		field := strings.TrimPrefix(op.Path, "/spec/containers/0/")
		list := map[string]corev1.ResourceList{"resources/requests/memory": ct.Resources.Requests, "resources/limits/memory": ct.Resources.Limits}[field]
		switch {
		case op.Op == "test" && field == "name":
			if ct.Name != op.Value {
				return invalid("test failed")
			}
		case op.Op == "test":
			if q := list["memory"]; q.String() != op.Value {
				return invalid("test failed")
			}
		case op.Op == "replace" && list != nil:
			list["memory"] = resource.MustParse(op.Value)
		default:
			return fmt.Errorf("unexpected operation %v", op)
		}
	}
	if req, lim := memoryOf(ct.Resources); lim > 0 && req > lim {
		return invalid("must be less than or equal to memory limit")
	}
	pod.Generation++
	if err := c.Update(ctx, pod); err != nil {
		return err
	}
	req, lim := memoryOf(ct.Resources)
	h.mu.Lock()
	h.patches = append(h.patches, fmt.Sprintf("%s %d %d", pod.Name, req/mib, lim/mib))
	h.mu.Unlock()
	pod.DeepCopyInto(obj.(*corev1.Pod))
	return nil
}

// kubelet applies every pod's spec.
func (h *harness) kubelet() {
	h.Helper()
	var pods corev1.PodList
	if err := h.c.List(h.ctx, &pods); err != nil {
		h.Fatal(err)
	}
	for i := range pods.Items {
		pod := &pods.Items[i]
		pod.Status.ContainerStatuses[0].Resources = pod.Spec.Containers[0].Resources.DeepCopy()
		pod.Status.Conditions = nil
		// A conflict means the operator got there first. The next call applies its change.
		if err := h.c.Status().Update(h.ctx, pod); err != nil && !apierrors.IsConflict(err) {
			h.Fatal(err)
		}
	}
}

func (h *harness) reconcile() ctrl.Result {
	h.Helper()
	res, err := h.r.Reconcile(h.ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "ns", Name: "p"}})
	if err != nil {
		h.Fatal(err)
	}
	return res
}

// run advances time in one-second steps, reconciling at each.
func (h *harness) run(seconds int, applyResizes bool) {
	h.Helper()
	for range seconds {
		h.reconcile()
		if applyResizes {
			h.kubelet()
		}
		h.advance(time.Second)
	}
	h.reconcile()
}

func (h *harness) seen() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.patches...)
}

func (h *harness) state(pod string) reclaimv1.PodState {
	h.Helper()
	var p reclaimv1.ReclaimPolicy
	if err := h.c.Get(h.ctx, types.NamespacedName{Namespace: "ns", Name: "p"}, &p); err != nil {
		h.Fatal(err)
	}
	for _, s := range p.Status.Pods {
		if s.Name == pod {
			return s
		}
	}
	h.Fatalf("no state for %s", pod)
	return reclaimv1.PodState{}
}

func (h *harness) eventually(what string, ok func() bool) {
	h.Helper()
	for range 400 {
		if ok() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	h.Fatalf("timed out waiting for %s; patches %v", what, h.seen())
}

// watching waits until the operator watches the agent with a watermark.
func (h *harness) watching(a *fakeAgent) {
	h.Helper()
	h.eventually("a watch", func() bool {
		a.mu.Lock()
		defer a.mu.Unlock()
		for _, mark := range a.watchers {
			if mark > 0 {
				return true
			}
		}
		return false
	})
}

func (h *harness) agent(ip string, live, dirty int64) *fakeAgent {
	a := &fakeAgent{live: live, dirty: dirty, watchers: map[chan agent.Event]int64{}, wants: map[chan agent.Event]agent.Watch{}}
	h.agents[ip+":9443"] = a
	return a
}

func testPolicy(change func(*reclaimv1.ReclaimPolicySpec)) *reclaimv1.ReclaimPolicy {
	p := &reclaimv1.ReclaimPolicy{
		ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "p", Generation: 1, CreationTimestamp: metav1.Unix(1000, 0)},
		Spec: reclaimv1.ReclaimPolicySpec{
			Selector: metav1.LabelSelector{MatchLabels: map[string]string{"app": "x"}}, ContainerName: "app",
			Mode: reclaimv1.ModeEnforce, LimitPolicy: reclaimv1.LimitFixed,
			MinMemory: resource.MustParse("128Mi"), MaxMemory: resource.MustParse("1Gi"),
			HeadroomPercent: 20, GrowAtPercent: 80, MinShrinkPercent: 10, MaxConcurrentShrinks: 1, AgentPort: 9443,
			Window: metav1.Duration{Duration: 10 * time.Second}, Cooldown: metav1.Duration{Duration: 20 * time.Second},
			ResizeTimeout: metav1.Duration{Duration: 15 * time.Second}, AgentTimeout: metav1.Duration{Duration: 30 * time.Second},
		},
	}
	if change != nil {
		change(&p.Spec)
	}
	return p
}

func testPod(name, ip string, request, limit string) *corev1.Pod {
	res := corev1.ResourceRequirements{
		Requests: corev1.ResourceList{"memory": resource.MustParse(request), "cpu": resource.MustParse("100m")},
		Limits:   corev1.ResourceList{"memory": resource.MustParse(limit)},
	}
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: name, UID: types.UID("uid-" + name), Generation: 1, Labels: map[string]string{"app": "x"}},
		Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "app", Image: "x", Resources: res}}},
		Status: corev1.PodStatus{Phase: corev1.PodRunning, PodIP: ip,
			ContainerStatuses: []corev1.ContainerStatus{{Name: "app", Resources: res.DeepCopy()}}},
	}
}
