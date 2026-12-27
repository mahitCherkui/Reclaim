package controller

import (
	"github.com/prometheus/client_golang/prometheus"
	"sigs.k8s.io/controller-runtime/pkg/metrics"
)

var podLabels = []string{"namespace", "policy", "pod"}

func gauge(name, help string, labels ...string) *prometheus.GaugeVec {
	return prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: "reclaim_" + name, Help: help}, append(podLabels, labels...))
}

func counter(name, help string, labels ...string) *prometheus.CounterVec {
	return prometheus.NewCounterVec(prometheus.CounterOpts{Name: "reclaim_" + name, Help: help}, append([]string{"namespace", "policy"}, labels...))
}

func histogram(name, help string, labels ...string) *prometheus.HistogramVec {
	return prometheus.NewHistogramVec(prometheus.HistogramOpts{Name: "reclaim_" + name, Help: help,
		Buckets: prometheus.ExponentialBuckets(0.005, 2, 14)}, append([]string{"namespace", "policy"}, labels...))
}

var (
	mUsage       = gauge("container_usage_bytes", "Container memory usage (memory.current).")
	mNeeded      = gauge("container_needed_bytes", "Usage without page cache and allocator pages a purge would free.")
	mReclaimable = gauge("container_reclaimable_bytes", "Dirty and muzzy allocator pages.")
	mAllocated   = gauge("container_allocated_bytes", "Bytes the application has allocated.")
	mRequest     = gauge("container_request_bytes", "Memory request in the pod spec.")
	mLimit       = gauge("container_limit_bytes", "Memory limit in the pod spec.")
	mOriginal    = gauge("container_original_request_bytes", "Memory request before Reclaim changed it.")
	mTarget      = gauge("container_target_bytes", "Request the policy currently calls for.")
	mAgentUp     = gauge("agent_up", "1 if the pod's agent answers.")
	mBlocked     = gauge("growth_blocked", "1 while the pod waits for a larger request that was rejected or that the kubelet cannot apply.")
	mPhase       = gauge("pod_phase", "1 for the pod's current phase.", "phase")

	mCause       = gauge("growth_cause", "Confidence, 0 to 1, in the most likely reason for growing usage. Evidence, not proof.", "cause")
	mPerHour     = gauge("growth_bytes_per_hour", "Present rate of the growth that growth_cause names.")
	mFragments   = gauge("container_fragmentation_bytes", "Memory in pages that hold at least one allocation, beyond the allocations. A purge cannot free it.")
	mPredictions = counter("predictions_total", "Bursts predicted, by whether they came in time.", "result")

	mGuard = prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: "reclaim_guard_state",
		Help: "1 for the state of the policy's objective: Closed if it is met, Open if it was missed, Blind if it cannot be read."}, []string{"namespace", "policy", "state"})
	mRestoreFails = counter("restore_failures_total", "Pods whose original size could not be put back.")
	mEvictions    = counter("evictions_total", "Managed pods that the kubelet evicted, by what the node was short of: memory or other.", "resource")

	mFreed       = counter("freed_bytes_total", "Bytes by which usage fell across purges.")
	mResizes     = counter("resizes_total", "Finished resizes.", "direction", "result")
	mRefusals    = counter("refusals_total", "Times a pod became unmanageable, by reason.", "reason")
	mOOM         = counter("oom_kills_total", "OOM kills seen in managed containers, including SIGKILLs that Kubernetes gave no reason for.")
	mRestarts    = counter("restarts_total", "Restarts seen in managed containers, for any reason.")
	mSaved       = counter("reserved_saved_byte_seconds_total", "Integral over time of original request minus current request.")
	mShrinkCPU   = counter("shrink_cpu_seconds_total", "Estimated CPU cost of purges, including faulting the memory in again.")
	mAgentErrors = counter("agent_errors_total", "Failed agent calls.", "call")

	mPurgeSeconds  = histogram("purge_duration_seconds", "Time jemalloc spent purging.")
	mResizeSeconds = histogram("resize_duration_seconds", "Time from the patch until the kubelet reported it applied.", "direction")
	mGrowSeconds   = histogram("grow_patch_seconds", "Time from the watermark event until the API server accepted the growth.")
)

func init() {
	metrics.Registry.MustRegister(mUsage, mNeeded, mReclaimable, mAllocated, mRequest, mLimit, mOriginal, mTarget,
		mAgentUp, mBlocked, mPhase, mCause, mPerHour, mFragments, mPredictions, mGuard, mRestoreFails, mEvictions, mFreed, mResizes, mRefusals, mOOM, mRestarts, mSaved, mShrinkCPU, mAgentErrors, mPurgeSeconds, mResizeSeconds, mGrowSeconds)
}

// forgetPod removes a pod's series, so deleted pods do not linger on dashboards.
func forgetPod(namespace, policy, pod string) {
	l := prometheus.Labels{"namespace": namespace, "policy": policy, "pod": pod}
	for _, g := range []*prometheus.GaugeVec{mUsage, mNeeded, mReclaimable, mAllocated, mRequest, mLimit, mOriginal, mTarget, mAgentUp, mBlocked, mPhase, mCause, mPerHour, mFragments} {
		g.DeletePartialMatch(l)
	}
}

// initSeries creates a policy's series at zero. Prometheus cannot see the first increase of a
// series that did not exist before, so the first OOM kill or failure would go unnoticed.
func initSeries(namespace, policy string) {
	for _, c := range []*prometheus.CounterVec{mFreed, mRestoreFails, mOOM, mRestarts, mSaved, mShrinkCPU} {
		c.WithLabelValues(namespace, policy)
	}
	mEvictions.WithLabelValues(namespace, policy, "memory")
	mEvictions.WithLabelValues(namespace, policy, "other")
	for _, call := range []string{"stats", "purge", "watch"} {
		mAgentErrors.WithLabelValues(namespace, policy, call)
	}
	for _, direction := range []string{"shrink", "grow"} {
		mResizeSeconds.WithLabelValues(namespace, policy, direction)
		for _, result := range []string{"applied", "ResizeTimeout", "PatchRejected", "ResizeDeferred", "ResizeInfeasible", "ResizeError"} {
			mResizes.WithLabelValues(namespace, policy, direction, result)
		}
	}
	mPredictions.WithLabelValues(namespace, policy, "right")
	mPredictions.WithLabelValues(namespace, policy, "wrong")
	mPurgeSeconds.WithLabelValues(namespace, policy)
	mGrowSeconds.WithLabelValues(namespace, policy)
}
