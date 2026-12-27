package main

import (
	"cmp"
	"context"
	"fmt"
	"io"
	"strings"
	"text/tabwriter"
	"time"

	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/config"

	reclaimv1 "github.com/mahitCherkui/reclaim/operator/api/v1alpha1"
)

func readPolicies(ctx context.Context, kubeContext, namespace string) ([]reclaimv1.ReclaimPolicy, error) {
	cfg, err := config.GetConfigWithContext(kubeContext)
	if err != nil {
		return nil, err
	}
	scheme := runtime.NewScheme()
	if err := reclaimv1.AddToScheme(scheme); err != nil {
		return nil, err
	}
	c, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		return nil, err
	}
	var list reclaimv1.ReclaimPolicyList
	if err := c.List(ctx, &list, client.InNamespace(namespace)); err != nil {
		return nil, err
	}
	return list.Items, nil
}

// printStatus writes one line per pod and a total. Savings of pods under observation are only
// possible ones and are summed separately.
func printStatus(w io.Writer, policies []reclaimv1.ReclaimPolicy, now time.Time) error {
	if len(policies) == 0 {
		_, err := fmt.Fprintln(w, "no policies found")
		return err
	}
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "NAMESPACE\tPOLICY\tPOD\tORIGINAL\tREQUEST\tTARGET\tSAVED\tSTATE")
	var original, saved, possible int64
	var guards []string
	for _, p := range policies {
		if len(p.Status.Pods) == 0 {
			fmt.Fprintf(tw, "%s\t%s\t-\t-\t-\t-\t-\tno pods\n", p.Namespace, p.Name)
		}
		if g := p.Status.Guard; g != nil && g.State != "Closed" {
			guards = append(guards, fmt.Sprintf("%s/%s: %s", p.Namespace, p.Name, describeGuard(*g, now)))
		}
		for _, s := range p.Status.Pods {
			before, request, target := value(s.OriginalRequest), value(s.Request), value(s.Target)
			gain, shown := int64(0), "-"
			switch {
			case s.Phase == "Refused":
			case s.Phase == "Observing":
				if target > 0 {
					gain = max(0, before-target)
					shown = "could save " + size(gain)
				}
				possible += gain
			default:
				gain = max(0, before-request)
				shown = size(gain)
				saved += gain
			}
			if s.Phase != "Refused" {
				original += before
			}
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n", p.Namespace, p.Name, s.Name, size(before), size(request), size(target), shown, describe(s, now))
		}
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	if len(guards) > 0 {
		fmt.Fprintf(w, "\n%s\n", strings.Join(guards, "\n"))
	}
	_, err := fmt.Fprintf(w, "\nsaved %d MiB of %d MiB requested originally", saved>>20, original>>20)
	if err == nil && possible > 0 {
		_, err = fmt.Fprintf(w, "; pods in Observe mode could save another %d MiB", possible>>20)
	}
	if err == nil {
		_, err = fmt.Fprintln(w)
	}
	return err
}

// describeGuard says why the policy's objective holds up shrinks.
func describeGuard(g reclaimv1.GuardStatus, now time.Time) string {
	if g.State == "Blind" {
		return "the objective cannot be read, so nothing shrinks"
	}
	text := "the objective was missed, so nothing shrinks"
	if g.Until != nil && g.Until.After(now) {
		text += fmt.Sprintf(" for another %s", g.Until.Sub(now).Round(time.Second))
	}
	return text
}

func describe(s reclaimv1.PodState, now time.Time) string {
	text := s.Phase
	if s.Reason != "" && s.Reason != "ObserveMode" {
		text += " (" + s.Reason + ")"
	}
	left := func(until time.Time) time.Duration { return until.Sub(now).Round(time.Second) }
	switch {
	case s.Message != "":
		text += ": " + s.Message
	case s.Reason == "Paused":
	case s.ShrinkAfter != nil && left(s.ShrinkAfter.Time) > 0 && (s.NotBefore == nil || s.ShrinkAfter.After(s.NotBefore.Time)):
		text += fmt.Sprintf(", CPU budget allows the next shrink in %s", left(s.ShrinkAfter.Time))
	case s.NotBefore != nil && left(s.NotBefore.Time) > 0:
		text += fmt.Sprintf(", %s left", left(s.NotBefore.Time))
	}
	return cmp.Or(text, "-")
}

func value(q *resource.Quantity) int64 {
	if q == nil {
		return 0
	}
	return q.Value()
}

func size(v int64) string {
	if v == 0 {
		return "0"
	}
	return fmt.Sprintf("%dMi", v>>20)
}
