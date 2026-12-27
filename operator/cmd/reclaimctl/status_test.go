package main

import (
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	reclaimv1 "github.com/mahitCherkui/reclaim/operator/api/v1alpha1"
)

func TestPrintStatus(t *testing.T) {
	now := time.Unix(1000, 0)
	q := func(s string) *resource.Quantity { v := resource.MustParse(s); return &v }
	at := func(d time.Duration) *metav1.Time { v := metav1.NewTime(now.Add(d)); return &v }
	policies := []reclaimv1.ReclaimPolicy{{
		ObjectMeta: metav1.ObjectMeta{Namespace: "shop", Name: "web"},
		Status: reclaimv1.ReclaimPolicyStatus{Pods: []reclaimv1.PodState{
			{Name: "a", Phase: "Cooldown", Reason: "Shrunk", OriginalRequest: q("1Gi"), Request: q("300Mi"), NotBefore: at(20 * time.Second), ShrinkAfter: at(time.Minute)},
			{Name: "b", Phase: "Observing", Reason: "ObserveMode", OriginalRequest: q("1Gi"), Request: q("1Gi"), Target: q("400Mi")},
			{Name: "c", Phase: "Refused", Reason: "ManagedByVPA", Message: "a VPA resizes it", OriginalRequest: q("8Gi")},
			{Name: "d", Phase: "Observing", OriginalRequest: q("1Gi"), Request: q("1Gi")}, // no target yet: claims nothing
		}},
	}, {ObjectMeta: metav1.ObjectMeta{Namespace: "shop", Name: "empty"}}, {ObjectMeta: metav1.ObjectMeta{Namespace: "shop", Name: "slow"},
		Status: reclaimv1.ReclaimPolicyStatus{Guard: &reclaimv1.GuardStatus{State: "Open", Until: at(time.Minute)}}},
		{ObjectMeta: metav1.ObjectMeta{Namespace: "shop", Name: "dark"}, Status: reclaimv1.ReclaimPolicyStatus{Guard: &reclaimv1.GuardStatus{State: "Blind"}}}}
	var out strings.Builder
	if err := printStatus(&out, policies, now); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"724Mi", "CPU budget allows the next shrink in 1m0s", "could save 624Mi", "Refused (ManagedByVPA): a VPA resizes it", "no pods",
		"shop/slow: the objective was missed, so nothing shrinks for another 1m0s", "shop/dark: the objective cannot be read",
		"saved 724 MiB of 3072 MiB requested originally; pods in Observe mode could save another 624 MiB"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("missing %q in:\n%s", want, out.String())
		}
	}
	if strings.Count(out.String(), "could save") != 2 {
		t.Errorf("pod d has no target, so nothing can be claimed for it:\n%s", out.String())
	}
}

func TestPrintExplain(t *testing.T) {
	now := time.Unix(1000, 0)
	rate, decided := resource.MustParse("30Mi"), metav1.NewTime(now.Add(-time.Minute))
	policies := []reclaimv1.ReclaimPolicy{{ObjectMeta: metav1.ObjectMeta{Namespace: "shop", Name: "web"}, Status: reclaimv1.ReclaimPolicyStatus{Pods: []reclaimv1.PodState{
		{Name: "a", Phase: "Stable", Decision: "memory request lowered", DecidedAt: &decided, GrowthCause: "PossibleLeak", GrowthConfidencePercent: 90, GrowthPerHour: &rate},
		{Name: "b", Phase: "Stable"}}}}}
	var all, one strings.Builder
	if err := printExplain(&all, policies, "", now); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"memory request lowered (1m0s ago)", "PossibleLeak, 90% confidence, 30.0 MiB per hour; evidence, not proof", "none yet"} {
		if !strings.Contains(all.String(), want) {
			t.Errorf("missing %q in:\n%s", want, all.String())
		}
	}
	if err := printExplain(&one, policies, "b", now); err != nil || strings.Contains(one.String(), "shop/a") {
		t.Errorf("%v:\n%s", err, one.String())
	}
	if err := printExplain(&one, policies, "c", now); err == nil {
		t.Error("an unknown pod must be an error")
	}
}
