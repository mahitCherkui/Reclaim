package policy

import (
	"math"
	"time"
)

const (
	// peakSlots is how finely the horizon of a JointPeak is divided.
	peakSlots = 24
	// jointMarginPercent is the least that is added to the highest joint use seen.
	jointMarginPercent = 10
	// jointSpread is how many standard deviations of the peaks are added if that is more.
	jointSpread = 2
	// maxPodUse, 1 PiB, keeps an agent that reports nonsense from making the sum overflow.
	maxPodUse = 1 << 50
)

// JointPeak remembers the most that the pods of one node used at the same moment. The sum of what
// each uses at its own worst moment is larger, unless they all burst together.
type JointPeak struct {
	horizon time.Duration
	started time.Time
	pods    map[string]*jointPod
	sum     int64
	slot    int64
	slots   [peakSlots + 1]int64
}

type jointPod struct {
	since         time.Time
	use, original int64
}

// NewJointPeak watches over horizon.
func NewJointPeak(horizon time.Duration, now time.Time) *JointPeak {
	return &JointPeak{horizon: horizon, started: now, pods: map[string]*jointPod{}}
}

// Set records what one pod uses now and what it requested originally. O(1).
func (j *JointPeak) Set(now time.Time, pod string, use, original int64) {
	use = min(max(0, use), maxPodUse)
	p := j.pods[pod]
	if p == nil {
		p = &jointPod{since: now}
		j.pods[pod] = p
	}
	j.sum += use - p.use
	p.use, p.original = use, original
	j.roll(now)
	i := j.slot % int64(len(j.slots))
	j.slots[i] = max(j.slots[i], j.sum)
}

// Remove forgets a pod. Peaks it took part in are kept: another pod may do the same.
func (j *JointPeak) Remove(pod string) {
	if p := j.pods[pod]; p != nil {
		j.sum -= p.use
		delete(j.pods, pod)
	}
}

// Empty reports whether no pod is left.
func (j *JointPeak) Empty() bool { return len(j.pods) == 0 }

func (j *JointPeak) roll(now time.Time) {
	slot := int64(now.Sub(j.started) / (j.horizon / peakSlots))
	for ; j.slot < slot && slot-j.slot <= int64(len(j.slots)); j.slot++ {
		j.slots[(j.slot+1)%int64(len(j.slots))] = j.sum
	}
	if j.slot < slot {
		j.slot = slot
		for i := range j.slots { // Nobody reported for a whole horizon.
			j.slots[i] = j.sum
		}
	}
}

// Spare is how much of the pods' original requests can be given away: what they were never seen to
// use together, less a margin. The highest peak seen says little about the next one if peaks vary,
// so the margin grows with their standard deviation. A pod that was not seen for a whole horizon
// gives nothing: its use counts, its request does not. After that long without any, Spare is 0.
//
// Suppose F is freed. The scheduler fills the node until requests reach what the node has, A, so the
// pods that move in request at most A - (original - F). If they use all of it while the others
// repeat their joint peak P, the node needs P + A - original + F, which fits as long as
// F <= original - P.
func (j *JointPeak) Spare(now time.Time) int64 {
	if now.Sub(j.started) < j.horizon {
		return 0
	}
	j.roll(now)
	original := int64(0)
	for _, p := range j.pods {
		if now.Sub(p.since) >= j.horizon {
			original += p.original
		}
	}
	peak, sum, squares := 0.0, 0.0, 0.0
	for i, s := range j.slots {
		v := float64(s)
		peak = max(peak, v)
		if int64(i) != j.slot%int64(len(j.slots)) { // The present one has only just begun.
			sum, squares = sum+v, squares+v*v
		}
	}
	n := float64(peakSlots)
	spread := math.Sqrt(max(0, squares/n-(sum/n)*(sum/n)))
	return max(0, original-int64(peak+max(peak*jointMarginPercent/100, jointSpread*spread)))
}
