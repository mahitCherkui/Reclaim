package main

import (
	"os"
	"slices"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/yaml"
)

func deployment(podFields, containerFields string) string {
	return `apiVersion: apps/v1
kind: Deployment
metadata: {name: web}
spec:
  template:
    spec:
` + podFields + `
      containers:
        - name: app
          image: shop/web:1
          resources: {requests: {memory: 1Gi}, limits: {memory: 1Gi}}
` + containerFields
}

func run1(t *testing.T, in string, args ...string) (out, notes string, err error) {
	t.Helper()
	var o, n strings.Builder
	err = inject(append([]string{"-image", "agent:1"}, args...), strings.NewReader(in), &o, &n)
	return o.String(), n.String(), err
}

// injected runs inject and decodes the result strictly, so a misspelled field fails.
func injected(t *testing.T, in string, args ...string) (corev1.PodSpec, string) {
	t.Helper()
	out, notes, err := run1(t, in, args...)
	if err != nil {
		t.Fatal(err)
	}
	var d appsv1.Deployment
	if err := yaml.UnmarshalStrict([]byte(out), &d); err != nil {
		t.Fatalf("%v in\n%s", err, out)
	}
	return d.Spec.Template.Spec, notes
}

func envOf(c corev1.Container, name string) string {
	for _, e := range c.Env {
		if e.Name == name {
			return e.Value
		}
	}
	return ""
}

func TestInjectAttaches(t *testing.T) {
	pod, notes := injected(t, deployment("      initContainers: [{name: migrate, image: m}]", ""))
	var names []string
	for _, c := range pod.InitContainers {
		names = append(names, c.Name)
	}
	if !slices.Equal(names, []string{"reclaim-install", "reclaim-agent", "migrate"}) {
		t.Errorf("init containers: %v", names)
	}
	side := pod.InitContainers[1]
	if side.RestartPolicy == nil || *side.RestartPolicy != corev1.ContainerRestartPolicyAlways || side.Image != "agent:1" || side.Ports[0].ContainerPort != 9443 {
		t.Errorf("sidecar: %+v", side)
	}
	if got := envOf(pod.Containers[0], "LD_PRELOAD"); got != library {
		t.Errorf("LD_PRELOAD = %q", got)
	}
	if m := pod.Containers[0].VolumeMounts; len(pod.Volumes) != 3 || len(m) != 2 || m[0].ReadOnly || !m[1].ReadOnly {
		t.Errorf("volumes %+v, mounts %+v", pod.Volumes, pod.Containers[0].VolumeMounts)
	}
	for _, m := range side.VolumeMounts {
		if m.Name == libraryVolume {
			t.Error("the sidecar has no use for the library")
		}
	}
	if pod.Containers[0].Resources.Requests.Memory().String() != "1Gi" {
		t.Error("the service's own resources must not change")
	}
	if !strings.Contains(notes, `Deployment/web: attached to container "app"`) {
		t.Errorf("notes: %s", notes)
	}
}

func TestInjectSharesTheSocket(t *testing.T) {
	for name, tc := range map[string]struct {
		pod, container string
		user, fsGroup  int64
	}{
		"fsGroup is there":           {"      securityContext: {fsGroup: 7, runAsUser: 1000}", "", 65532, 7},
		"user of the pod":            {"      securityContext: {runAsUser: 1000}", "", 1000, 0},
		"user of the container wins": {"      securityContext: {runAsUser: 1000}", "          securityContext: {runAsUser: 2000}", 2000, 0},
		"unknown user":               {"", "", 65532, 65532},
		"root":                       {"      securityContext: {runAsUser: 0}", "", 65532, 65532},
	} {
		t.Run(name, func(t *testing.T) {
			pod, _ := injected(t, deployment(tc.pod, tc.container))
			for _, c := range pod.InitContainers {
				if got := *c.SecurityContext.RunAsUser; got != tc.user {
					t.Errorf("%s runs as %d, want %d", c.Name, got, tc.user)
				}
			}
			var fsGroup int64
			if pod.SecurityContext != nil && pod.SecurityContext.FSGroup != nil {
				fsGroup = *pod.SecurityContext.FSGroup
			}
			if fsGroup != tc.fsGroup {
				t.Errorf("fsGroup %d, want %d", fsGroup, tc.fsGroup)
			}
		})
	}
}

func TestInjectKeepsAnotherPreload(t *testing.T) {
	pod, _ := injected(t, deployment("", `          env: [{name: LD_PRELOAD, value: /usr/lib/libjemalloc.so.2}]`))
	if got := envOf(pod.Containers[0], "LD_PRELOAD"); got != "/usr/lib/libjemalloc.so.2:"+library {
		t.Errorf("LD_PRELOAD = %q", got)
	}
}

func TestInjectRefuses(t *testing.T) {
	for want, in := range map[string]string{
		"no memory request":        strings.Replace(deployment("", ""), "{requests: {memory: 1Gi}, limits: {memory: 1Gi}}", "{requests: {cpu: 1}}", 1),
		"restarts when its memory": deployment("", "          resizePolicy: [{resourceName: memory, restartPolicy: RestartContainer}]"),
		"pod-level resources":      deployment("      resources: {limits: {memory: 2Gi}}", ""),
		"choose one":               deployment("", "        - {name: proxy, image: p}"),
		"takes LD_PRELOAD":         deployment("", "          env: [{name: LD_PRELOAD, valueFrom: {configMapKeyRef: {name: a, key: b}}}]"),
		"already has a volume":     deployment("      volumes: [{name: reclaim, emptyDir: {}}]", ""),
		"nothing to attach to":     "kind: Service\nmetadata: {name: web}\n",
	} {
		// A good workload first: a failure must not let part of the input through.
		out, _, err := run1(t, in)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("want an error with %q, got %v", want, err)
		}
		if want != "nothing to attach to" {
			out, _, err = run1(t, strings.Replace(deployment("", ""), "name: web", "name: good", 1)+"---\n"+in)
		}
		if err == nil || out != "" {
			t.Errorf("%s: err %v, output %q", want, err, out)
		}
	}
	if err := inject(nil, strings.NewReader(deployment("", "")), &strings.Builder{}, &strings.Builder{}); err == nil {
		t.Error("the image is required")
	}
}

func TestInjectPassesTheRestThrough(t *testing.T) {
	service := "# keep this comment\nkind: Service\nmetadata: {name: web}\nspec: {ports: [{port: 80}]}\n"
	job := "kind: Job\nmetadata: {name: once}\nspec: {template: {spec: {containers: [{name: a}]}}}\n"
	other := strings.Replace(deployment("", ""), "name: web", "name: other", 1)
	out, _, err := run1(t, service+"---\n"+deployment("", "")+"---\n"+job+"---\n"+other, "-name", "web")
	if err != nil {
		t.Fatal(err)
	}
	docs := strings.Split(out, "---\n")
	if len(docs) != 4 || docs[0] != service || docs[2] != job || strings.TrimSpace(docs[3]) != strings.TrimSpace(other) {
		t.Errorf("other documents changed:\n%s", out)
	}
	if strings.Count(out, "name: reclaim-agent\n") != 1 {
		t.Errorf("want one sidecar:\n%s", out)
	}
}

func TestInjectTwiceChangesNothing(t *testing.T) {
	once, _, err := run1(t, deployment("", ""))
	if err != nil {
		t.Fatal(err)
	}
	twice, notes, err := run1(t, once)
	if err != nil || twice != once || !strings.Contains(notes, "already has the sidecar") {
		t.Errorf("err %v, notes %q, same %v", err, notes, twice == once)
	}
}

func TestInjectUpgradesTheImage(t *testing.T) {
	once, _, err := run1(t, deployment("", ""))
	if err != nil {
		t.Fatal(err)
	}
	pod, notes := injected(t, once, "-image", "reg/agentd:new")
	if len(pod.InitContainers) != 2 || pod.InitContainers[0].Image != "reg/agentd:new" || pod.InitContainers[1].Image != "reg/agentd:new" || !strings.Contains(notes, "reg/agentd:new") {
		t.Errorf("notes %q, containers %+v", notes, pod.InitContainers)
	}
}

func TestInjectList(t *testing.T) {
	in := `{"apiVersion":"v1","kind":"List","items":[{"apiVersion":"v1","kind":"Pod","metadata":{"name":"p"},"spec":{"priority":1000000,"containers":[{"name":"a","resources":{"limits":{"memory":"1Gi"}}}]}}]}`
	out, _, err := run1(t, in)
	if err != nil || !strings.Contains(out, "reclaim-agent") || !strings.Contains(out, "priority: 1000000\n") {
		t.Errorf("err %v:\n%s", err, out)
	}
}

func TestInjectWarnsAboutQoS(t *testing.T) {
	limits := "limits: {memory: 1Gi, cpu: 1}, requests: {memory: 1024Mi, cpu: 1000m}"
	in := strings.Replace(deployment("", ""), "requests: {memory: 1Gi}, limits: {memory: 1Gi}", limits, 1)
	if _, notes, err := run1(t, in); err != nil || !strings.Contains(notes, "Guaranteed to Burstable") {
		t.Errorf("err %v, notes %q", err, notes)
	}
	if _, notes, _ := run1(t, deployment("", "")); strings.Contains(notes, "Guaranteed") {
		t.Errorf("the pod was Burstable already: %q", notes)
	}
}

func TestInjectPort(t *testing.T) {
	pod, _ := injected(t, deployment("", ""), "-port", "19443")
	if side := pod.InitContainers[1]; envOf(side, "RECLAIM_LISTEN") != "0.0.0.0:19443" || side.Ports[0].ContainerPort != 19443 {
		t.Errorf("%+v", side)
	}
}

// The documented example is already attached. inject must agree with it about names.
func TestInjectKnowsTheExample(t *testing.T) {
	example, err := os.ReadFile("../../../deploy/examples/burstd.yaml")
	if err != nil {
		t.Fatal(err)
	}
	out, notes, err := run1(t, string(example), "-image", "reclaim/agentd:dev")
	if err != nil || !strings.Contains(notes, "already has the sidecar") || !strings.Contains(out, "# (reclaim)") {
		t.Errorf("err %v, notes %q", err, notes)
	}
}
