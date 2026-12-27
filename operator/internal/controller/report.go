package controller

import (
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	reclaimv1 "github.com/mahitCherkui/reclaim/operator/api/v1alpha1"
	"github.com/mahitCherkui/reclaim/operator/internal/diagnose"
	"github.com/mahitCherkui/reclaim/operator/internal/guard"
	"github.com/mahitCherkui/reclaim/operator/internal/machine"
)

// report publishes metrics and returns the state to save.
func (t *tracker) report(now time.Time) reclaimv1.PodState {
	t.mu.Lock()
	defer t.mu.Unlock()
	request, limit := t.memory()
	l := []string{t.policy.Namespace, t.policy.Name, t.pod.Name}
	mUsage.WithLabelValues(l...).Set(float64(t.usage))
	mNeeded.WithLabelValues(l...).Set(float64(t.stats.Needed()))
	mReclaimable.WithLabelValues(l...).Set(float64(t.stats.Reclaimable))
	mAllocated.WithLabelValues(l...).Set(float64(t.stats.Allocated))
	mRequest.WithLabelValues(l...).Set(float64(request))
	mLimit.WithLabelValues(l...).Set(float64(limit))
	mOriginal.WithLabelValues(l...).Set(float64(t.origReq))
	up := 0.0
	if now.Sub(t.lastSeen) < t.r.SyncPeriod*2 && !t.statsAt.IsZero() {
		up = 1
	}
	mAgentUp.WithLabelValues(l...).Set(up)
	if !t.savedAt.IsZero() && request < t.origReq {
		mSaved.WithLabelValues(l[:2]...).Add(float64(t.origReq-request) * now.Sub(t.savedAt).Seconds())
	}
	t.savedAt = now

	s, settled := t.state, t.settled
	out := reclaimv1.PodState{
		Name: t.pod.Name, UID: string(t.pod.UID), Phase: string(s.Phase), Reason: s.Reason,
		Since: timePtr(s.Since), NotBefore: timePtr(s.NotBefore), ShrunkAt: timePtr(s.ShrunkAt), ShrinkAfter: timePtr(s.ShrinkAfter), Restarts: &settled,
		Request: bytesQuantity(request), Growing: s.Growing, Failures: int32(s.Failures), Regrowths: int32(s.Regrowths),
		Reclaimable: bytesQuantity(t.stats.Reclaimable), OriginalRequest: bytesQuantity(t.origReq), OriginalLimit: bytesQuantity(t.origLim),
		LimitManaged: t.limitManaged,
	}
	switch {
	case s.Phase == machine.Resizing || s.Phase == machine.Backoff:
		out.Target, out.Previous = bytesQuantity(s.Target), bytesQuantity(s.Previous)
	case t.advisor.Full(now) && !t.statsAt.IsZero():
		out.Target = bytesQuantity(t.proposal())
	}
	if out.Target != nil {
		mTarget.WithLabelValues(l...).Set(float64(out.Target.Value()))
	}
	if !t.enforcing() {
		out.Phase, out.Reason = observing, "ObserveMode"
	}
	if t.enforcing() && s.Phase == machine.Stable {
		switch { // Worth knowing even while there is nothing to shrink.
		case t.paused():
			out.Reason = "Paused"
		case t.guarded != guard.Closed:
			out.Reason = objective[t.guarded]
		case t.waits != "":
			out.Reason = t.waits
		}
	}
	if t.rejected != "" {
		out.Reason = "GrowthRejected"
	}
	if now.Sub(t.foundAt) >= diagnoseEvery {
		if f := t.recorder.Diagnose(); f.Cause != diagnose.Learning || t.finding.Cause == "" {
			t.finding = f
		}
		t.foundAt = now
	}
	checked, right := t.advisor.Score()
	mPredictions.WithLabelValues(l[0], l[1], "right").Add(float64(right - t.right))
	mPredictions.WithLabelValues(l[0], l[1], "wrong").Add(float64(checked - right - (t.checked - t.right)))
	t.checked, t.right = checked, right
	out.Decision, out.DecidedAt = t.decision, timePtr(t.decidedAt)
	out.GrowthCause, out.GrowthConfidencePercent = string(t.finding.Cause), int32(100*t.finding.Confidence)
	if t.finding.PerHour > 0 {
		out.GrowthPerHour = bytesQuantity(t.finding.PerHour)
	}
	mCause.DeletePartialMatch(map[string]string{"namespace": l[0], "policy": l[1], "pod": l[2]})
	mCause.WithLabelValues(append(l, out.GrowthCause)...).Set(t.finding.Confidence)
	mPerHour.WithLabelValues(l...).Set(float64(t.finding.PerHour))
	mFragments.WithLabelValues(l...).Set(float64(max(0, t.stats.Active-t.stats.Allocated)))
	if t.finding.Cause == diagnose.PossibleLeak && !t.leakSaid {
		t.event(corev1.EventTypeWarning, "PossibleLeak", "Diagnose", "the memory the application holds even when quiet keeps growing, by about %d MiB an hour over the last %s; this is a sign of a leak, not proof",
			t.finding.PerHour>>20, t.finding.Span.Round(time.Second))
	}
	t.leakSaid = t.finding.Cause == diagnose.PossibleLeak
	if up == 0 {
		out.Message = "the agent does not answer; is the sidecar running and libreclaim.so preloaded?"
	}
	mPhase.DeletePartialMatch(map[string]string{"namespace": l[0], "policy": l[1], "pod": l[2]})
	mPhase.WithLabelValues(append(l, out.Phase)...).Set(1)
	blocked := 0.0
	if growthBlocked(out, t.spec.ResizeTimeout.Duration, now) {
		blocked = 1
	}
	mBlocked.WithLabelValues(l...).Set(blocked)
	return out
}

// growthBlocked reports whether a growth is waiting for more than the usual moment.
func growthBlocked(s reclaimv1.PodState, patience time.Duration, now time.Time) bool {
	return s.Reason == "GrowthRejected" ||
		s.Growing && (strings.HasPrefix(s.Reason, "Resize") || now.Sub(timeOf(s.Since)) > patience)
}

func timePtr(v time.Time) *metav1.Time {
	if v.IsZero() {
		return nil
	}
	m := metav1.NewTime(v)
	return &m
}

func timeOf(v *metav1.Time) time.Time {
	if v == nil {
		return time.Time{}
	}
	return v.Time
}
