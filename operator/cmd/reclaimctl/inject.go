package main

import (
	"bufio"
	"bytes"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"slices"

	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/util/json"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
	"sigs.k8s.io/yaml"
)

const (
	agentContainer   = "reclaim-agent"
	installContainer = "reclaim-install"
	socketVolume     = "reclaim"
	tlsVolume        = "reclaim-tls"
	socketDir        = "/run/reclaim"
	libraryVolume    = "reclaim-lib"
	libraryDir       = "/opt/reclaim"
	library          = libraryDir + "/libreclaim.so"
	agentUser        = int64(65532) // The user in the agent's image.
)

// Kinds whose pods live long enough to be worth managing.
var workloads = []string{"Pod", "Deployment", "StatefulSet", "DaemonSet", "ReplicaSet"}

type object = map[string]any

// injector adds the library and the sidecar to workloads in a stream of manifests.
type injector struct {
	image, container, name string
	port                   int64

	notes           io.Writer
	attached, found int
}

func inject(args []string, in io.Reader, out, notes io.Writer) error {
	i := injector{notes: notes}
	fs := flag.NewFlagSet("inject", flag.ContinueOnError)
	fs.SetOutput(notes)
	file := fs.String("f", "-", "manifest to read; - is standard input")
	fs.StringVar(&i.image, "image", "", "agent image, for example REGISTRY/reclaim-agentd:TAG (required)")
	fs.StringVar(&i.container, "container", "", "container to manage; needed if a pod has several")
	fs.StringVar(&i.name, "name", "", "change only the workload with this name")
	fs.Int64Var(&i.port, "port", 9443, "port of the sidecar; a policy needs the same agentPort")
	if err := fs.Parse(args); err != nil {
		return err
	}
	switch {
	case fs.NArg() > 0:
		return fmt.Errorf("unexpected argument %q; name the manifest with -f", fs.Arg(0))
	case i.image == "":
		return errors.New("inject needs -image, because no image is published yet")
	case i.port < 1024 || i.port > 65535:
		return errors.New("-port must be between 1024 and 65535, because the sidecar is not root")
	}
	if *file != "-" {
		f, err := os.Open(*file)
		if err != nil {
			return err
		}
		defer f.Close()
		in = f
	}
	// Written only when every document is fine, so that a pipe never applies half of the input.
	var result bytes.Buffer
	if err := i.stream(in, &result); err != nil {
		return err
	}
	if i.found == 0 {
		return errors.New("found nothing to attach to")
	}
	_, err := result.WriteTo(out)
	return err
}

func (i *injector) stream(in io.Reader, out io.Writer) error {
	r := utilyaml.NewYAMLReader(bufio.NewReader(in))
	for first := true; ; first = false {
		doc, err := r.Read()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		raw, err := yaml.YAMLToJSON(doc)
		if err != nil {
			return err
		}
		var o object
		if err := json.Unmarshal(raw, &o); err != nil {
			return err
		}
		before := i.attached
		if err := i.document(o); err != nil {
			return err
		}
		if i.attached != before { // Anything else is passed on as it was, comments included.
			if doc, err = yaml.Marshal(o); err != nil {
				return err
			}
		}
		if !first {
			fmt.Fprintln(out, "---")
		}
		if _, err := out.Write(append(bytes.TrimRight(doc, "\n"), '\n')); err != nil {
			return err
		}
	}
}

func (i *injector) document(o object) error {
	kind, _ := o["kind"].(string)
	if kind == "List" {
		for _, item := range list(o, "items") {
			if err := i.document(item); err != nil {
				return err
			}
		}
		return nil
	}
	name, _ := child(o, "metadata")["name"].(string)
	if !slices.Contains(workloads, kind) || i.name != "" && i.name != name {
		return nil
	}
	pod := child(o, "spec")
	if kind != "Pod" {
		pod = child(child(pod, "template"), "spec")
	}
	note := func(format string, args ...any) {
		fmt.Fprintf(i.notes, "%s/%s: %s\n", kind, name, fmt.Sprintf(format, args...))
	}
	if err := i.pod(pod, note); err != nil {
		return fmt.Errorf("%s/%s: %w", kind, name, err)
	}
	return nil
}

func (i *injector) pod(pod object, note func(string, ...any)) error {
	containers := list(pod, "containers")
	if agent := named(list(pod, "initContainers"), agentContainer); agent != nil {
		i.found++
		if agent["image"] == i.image {
			note("already has the sidecar; left as it is")
			return nil
		}
		agent["image"] = i.image // Library and sidecar come from the same image, so both are upgraded.
		if install := named(list(pod, "initContainers"), installContainer); install != nil {
			install["image"] = i.image
		}
		i.attached++
		note("already has the sidecar; its image is now %s", i.image)
		return nil
	}
	c := named(containers, i.container)
	switch {
	case i.container != "" && c == nil:
		note("has no container %q; left as it is", i.container)
		return nil
	case i.container == "" && len(containers) != 1:
		return fmt.Errorf("has %d containers; choose one with -container", len(containers))
	case i.container == "":
		c = containers[0]
	}
	if err := supported(pod, c); err != nil {
		return err
	}
	wasGuaranteed := guaranteed(slices.Concat(list(pod, "initContainers"), containers))

	if err := preload(c); err != nil {
		return err
	}
	add(c, "volumeMounts", object{"name": socketVolume, "mountPath": socketDir},
		object{"name": libraryVolume, "mountPath": libraryDir, "readOnly": true})
	add(pod, "volumes", object{"name": socketVolume, "emptyDir": object{}}, object{"name": libraryVolume, "emptyDir": object{}},
		object{"name": tlsVolume, "secret": object{"secretName": "reclaim-agent-tls"}})

	security := func() object {
		return object{"allowPrivilegeEscalation": false, "readOnlyRootFilesystem": true, "runAsNonRoot": true,
			"capabilities": object{"drop": []any{"ALL"}}, "seccompProfile": object{"type": "RuntimeDefault"}}
	}
	user, group, shared := shareUser(pod, c, note)
	own := func(name string, more object) object {
		s := security()
		if shared {
			s["runAsUser"] = user
			if group != nil {
				s["runAsGroup"] = group
			}
		} else {
			s["runAsUser"] = agentUser
		}
		o := object{"name": name, "image": i.image, "securityContext": s, "resources": object{
			"requests": object{"cpu": "10m", "memory": "16Mi"}, "limits": object{"memory": "32Mi"}}}
		for k, v := range more {
			o[k] = v
		}
		return o
	}
	mount := object{"name": socketVolume, "mountPath": socketDir}
	env := []any{object{"name": "RECLAIM_TLS_DIR", "value": "/etc/reclaim/tls"}}
	if i.port != 9443 {
		env = append(env, object{"name": "RECLAIM_LISTEN", "value": fmt.Sprintf("0.0.0.0:%d", i.port)})
	}
	// First, so that the library is there and the sidecar runs before anything else starts.
	existing, _ := pod["initContainers"].([]any)
	pod["initContainers"] = append([]any{
		own(installContainer, object{"args": []any{"install", libraryDir},
			"volumeMounts": []any{object{"name": libraryVolume, "mountPath": libraryDir}}}),
		own(agentContainer, object{"restartPolicy": "Always", "env": env,
			"ports":        []any{object{"name": "reclaim", "containerPort": i.port}},
			"volumeMounts": []any{mount, object{"name": tlsVolume, "mountPath": "/etc/reclaim/tls", "readOnly": true}}}),
	}, existing...)

	if wasGuaranteed {
		note("its QoS class changes from Guaranteed to Burstable, because the sidecar's request is below its limit")
	}
	if pod["hostNetwork"] == true {
		note("uses the host's network, so port %d must be free on every node", i.port)
	}
	i.attached++
	i.found++
	note("attached to container %q", c["name"])
	return nil
}

// supported finds what would make the operator refuse the pod or the API server reject it.
func supported(pod, c object) error {
	if pod["resources"] != nil {
		return errors.New("pod-level resources are not supported")
	}
	r := child(c, "resources")
	if child(r, "requests")["memory"] == nil && child(r, "limits")["memory"] == nil {
		return fmt.Errorf("container %q has no memory request, so there is nothing to lower", c["name"])
	}
	for _, p := range list(c, "resizePolicy") {
		if p["resourceName"] == "memory" && p["restartPolicy"] != "NotRequired" {
			return fmt.Errorf("container %q restarts when its memory is resized; set its resizePolicy for memory to NotRequired", c["name"])
		}
	}
	for _, v := range list(pod, "volumes") {
		if slices.Contains([]any{socketVolume, libraryVolume, tlsVolume}, v["name"]) {
			return fmt.Errorf("already has a volume named %q", v["name"])
		}
	}
	for _, m := range list(c, "volumeMounts") {
		if m["mountPath"] == socketDir || m["mountPath"] == libraryDir {
			return fmt.Errorf("container %q already mounts something at %s", c["name"], m["mountPath"])
		}
	}
	return nil
}

// preload adds the library to LD_PRELOAD. Many services already load jemalloc that way.
func preload(c object) error {
	for _, e := range list(c, "env") {
		if e["name"] != "LD_PRELOAD" {
			continue
		}
		if e["valueFrom"] != nil {
			return fmt.Errorf("container %q takes LD_PRELOAD from elsewhere; add %s to it there", c["name"], library)
		}
		if old, _ := e["value"].(string); old != "" {
			e["value"] = old + ":" + library // ld.so accepts colons and spaces, also mixed.
			return nil
		}
		e["value"] = library
		return nil
	}
	add(c, "env", object{"name": "LD_PRELOAD", "value": library})
	return nil
}

// shareUser lets the sidecar open the service's socket, which only its user and group may. An
// fsGroup does that already. Otherwise the sidecar runs as the service's user. If that is unknown
// or root, the pod gets an fsGroup.
func shareUser(pod, c object, note func(string, ...any)) (user, group any, shared bool) {
	security := child(pod, "securityContext")
	if security["fsGroup"] != nil {
		return nil, nil, false
	}
	of := func(key string) any {
		if v := child(c, "securityContext")[key]; v != nil {
			return v
		}
		return security[key]
	}
	if uid := of("runAsUser"); uid != nil && uid != int64(0) {
		return uid, of("runAsGroup"), true
	}
	security["fsGroup"] = agentUser
	if security["fsGroupChangePolicy"] == nil {
		security["fsGroupChangePolicy"] = "OnRootMismatch"
	}
	pod["securityContext"] = security
	note("set fsGroup %d, because the container's user is root or unknown. Kubernetes gives that group access to the pod's volumes, "+
		"which can take long for large ones. To avoid it, set runAsUser", agentUser)
	return nil, nil, false
}

// guaranteed reports whether Kubernetes would give a pod of these containers the class Guaranteed.
func guaranteed(containers []object) bool {
	for _, c := range containers {
		r := child(c, "resources")
		for _, name := range []string{"cpu", "memory"} {
			limit, request := child(r, "limits")[name], child(r, "requests")[name]
			if limit == nil {
				return false
			}
			if request == nil { // Defaults to the limit.
				continue
			}
			a, errA := resource.ParseQuantity(fmt.Sprint(limit))
			b, errB := resource.ParseQuantity(fmt.Sprint(request))
			if errA != nil || errB != nil || a.Cmp(b) != 0 {
				return false
			}
		}
	}
	return len(containers) > 0
}

// child returns o[key] as an object, or an empty one that is not part of o.
func child(o object, key string) object {
	if v, ok := o[key].(object); ok && v != nil {
		return v
	}
	return object{}
}

func list(o object, key string) []object {
	items, _ := o[key].([]any)
	out := make([]object, 0, len(items))
	for _, item := range items {
		if v, ok := item.(object); ok {
			out = append(out, v)
		}
	}
	return out
}

func named(items []object, name string) object {
	for _, o := range items {
		if o["name"] == name {
			return o
		}
	}
	return nil
}

func add(o object, key string, items ...any) {
	old, _ := o[key].([]any)
	o[key] = append(slices.Clip(old), items...)
}
