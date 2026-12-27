package sim

import (
	"strconv"
	"time"

	"github.com/mahitCherkui/reclaim/operator/internal/policy"
)

// Node is a machine that identical-looking services queue up for.
type Node struct {
	Allocatable int64
	// LimitPercent bounds what is freed on the node; 0 sets no limit.
	LimitPercent int64
	// Joint lets the limit rise to what the pods were not seen to use together over Horizon, up to
	// CeilingPercent.
	Joint          bool
	Horizon        time.Duration
	CeilingPercent int64
	// Arrive is how often a waiting service may be scheduled. The first ones all start at once.
	Arrive time.Duration
}

// NodeResult is what happened on the node.
type NodeResult struct {
	Pods, MostPods int     // average and highest number running
	Reserved       float64 // time average, bytes
	// Overfull counts how often the services together held more than the node has, including free pages
	// that their allocators have not returned: the kernel cannot take those. It then kills one.
	// OverfullShare is the share of time.
	Overfull      int
	OverfullShare float64
	Shrinks       int
	Growths       int
}

// RunNode fills a node with the services of traces, in order, as long as requests fit.
func RunNode(traces []Trace, p Policy, w World, n Node) NodeResult {
	var running []*service
	var res NodeResult
	if n.Horizon <= 0 {
		n.Horizon = 24 * time.Hour
	}
	joint := policy.NewJointPeak(n.Horizon, time.Unix(0, 0))
	length := time.Duration(0)
	for _, t := range traces {
		length = max(length, t.Duration())
	}
	reserved := func() (sum int64) {
		for _, s := range running {
			sum += s.reserved()
		}
		return sum
	}
	over, steps, podSteps := false, 0, 0
	for at := time.Duration(0); at <= length; at += w.Step {
		now := time.Unix(0, 0).Add(at)
		for at%n.Arrive == 0 && len(running) < len(traces) && reserved()+p.Bounds.Max <= n.Allocatable {
			s := newService(traces[len(running)], p, w, at)
			for s.next < len(s.trace) && s.trace[s.next].At < at {
				s.next++
			}
			running = append(running, s)
			if at > 0 {
				break
			}
		}
		use := int64(0)
		for i, s := range running {
			grant := func(target int64) int64 {
				limit := n.Allocatable / 100 * n.LimitPercent
				if n.LimitPercent == 0 {
					return target
				}
				if n.Joint {
					limit = max(limit, min(joint.Spare(now), n.Allocatable/100*n.CeilingPercent))
				}
				freed := int64(0)
				for j, o := range running {
					if j != i {
						freed += p.Bounds.Max - o.size()
					}
				}
				return p.Bounds.Max - max(0, min(p.Bounds.Max-target, limit-freed))
			}
			s.step(at, grant)
			use += s.usage
			joint.Set(now, strconv.Itoa(i), s.usage, p.Bounds.Max)
		}
		if use > n.Allocatable {
			if !over {
				res.Overfull++
			}
			res.OverfullShare++
		}
		over = use > n.Allocatable
		steps++
		podSteps += len(running)
		res.Reserved += float64(reserved())
		res.MostPods = max(res.MostPods, len(running))
	}
	res.Pods = (podSteps + steps/2) / steps
	res.Reserved /= float64(steps)
	res.OverfullShare /= float64(steps)
	for _, s := range running {
		res.Shrinks += s.res.Shrinks
		res.Growths += s.res.Growths
	}
	return res
}
