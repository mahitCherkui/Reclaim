package v1alpha1

import (
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// Mode says whether the operator may change pods.
// +kubebuilder:validation:Enum=Observe;Enforce
type Mode string

// LimitPolicy says what happens to the memory limit when the request changes.
// +kubebuilder:validation:Enum=Fixed;Follow
type LimitPolicy string

const (
	// ModeObserve only reports what would be done.
	ModeObserve Mode = "Observe"
	// ModeEnforce purges and resizes.
	ModeEnforce Mode = "Enforce"

	// LimitFixed leaves the limit alone and moves only the request.
	LimitFixed LimitPolicy = "Fixed"
	// LimitFollow keeps the limit equal to the request.
	LimitFollow LimitPolicy = "Follow"
)

// Strategy is how the operator decides when to shrink, by how much, and when to grow.
// +kubebuilder:validation:Enum=Reactive;Learned
type Strategy string

const (
	// StrategyReactive shrinks to the peak of the window plus headroom, and grows when usage
	// crosses growAtPercent.
	StrategyReactive Strategy = "Reactive"
	// StrategyLearned learns from each pod's own quiet periods when a shrink pays and when the next
	// burst is due. Until a pod has shown enough of them it behaves like Reactive.
	StrategyLearned Strategy = "Learned"
)

// ReclaimPolicySpec selects pods and bounds how they are resized.
// +kubebuilder:validation:XValidation:rule="quantity(string(self.minMemory)).compareTo(quantity(string(self.maxMemory))) <= 0",message="minMemory must not be greater than maxMemory"
type ReclaimPolicySpec struct {
	// Selector chooses pods in the policy's namespace. An empty selector is rejected.
	// +kubebuilder:validation:XValidation:rule="(has(self.matchLabels) && size(self.matchLabels) > 0) || (has(self.matchExpressions) && size(self.matchExpressions) > 0)",message="selector must not be empty"
	Selector metav1.LabelSelector `json:"selector"`

	// ContainerName is the container to resize. It cannot be changed: create another policy instead.
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="containerName cannot be changed"
	// +kubebuilder:validation:MinLength=1
	ContainerName string `json:"containerName"`

	// Mode is Observe or Enforce.
	// +kubebuilder:default=Observe
	// +optional
	Mode Mode `json:"mode,omitempty"`

	// LimitPolicy is Fixed or Follow. Guaranteed pods need Follow.
	// +kubebuilder:default=Fixed
	// +optional
	LimitPolicy LimitPolicy `json:"limitPolicy,omitempty"`

	// MinMemory is the lowest request the operator will set.
	MinMemory resource.Quantity `json:"minMemory"`

	// MaxMemory is the highest request, and with Follow the highest limit. With Fixed the container's
	// own limit stays as it is, and a request never goes above it.
	MaxMemory resource.Quantity `json:"maxMemory"`

	// HeadroomPercent is kept free above the observed need.
	// +kubebuilder:default=20
	// +kubebuilder:validation:Minimum=5
	// +kubebuilder:validation:Maximum=200
	// +optional
	HeadroomPercent int32 `json:"headroomPercent,omitempty"`

	// GrowAtPercent of the current request triggers growth.
	// +kubebuilder:default=80
	// +kubebuilder:validation:Minimum=30
	// +kubebuilder:validation:Maximum=95
	// +optional
	GrowAtPercent int32 `json:"growAtPercent,omitempty"`

	// MinShrinkPercent is the smallest reduction worth a resize.
	// +kubebuilder:default=10
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=90
	// +optional
	MinShrinkPercent int32 `json:"minShrinkPercent,omitempty"`

	// Window is how long the highest need is remembered.
	// +kubebuilder:validation:XValidation:rule="duration(self) >= duration('1s') && duration(self) <= duration('24h')",message="window must be a duration from 1s to 24h, such as 5m"
	// +kubebuilder:default="5m"
	// +optional
	Window metav1.Duration `json:"window,omitempty"`

	// Cooldown is the wait after any resize before the next shrink. Agents refuse to purge more
	// often than every 5 seconds.
	// +kubebuilder:validation:XValidation:rule="duration(self) >= duration('5s')",message="cooldown must be at least 5s"
	// +kubebuilder:default="2m"
	// +optional
	Cooldown metav1.Duration `json:"cooldown,omitempty"`

	// ResizeTimeout is how long a shrink may stay unapplied before it is undone, and a growth before it
	// is reported as blocked.
	// +kubebuilder:validation:XValidation:rule="duration(self) >= duration('5s')",message="resizeTimeout must be a duration of at least 5s"
	// +kubebuilder:default="60s"
	// +optional
	ResizeTimeout metav1.Duration `json:"resizeTimeout,omitempty"`

	// AgentTimeout is how long an agent may be unreachable before a shrunk pod gets its
	// original size back.
	// +kubebuilder:validation:XValidation:rule="duration(self) >= duration('5s')",message="agentTimeout must be a duration of at least 5s"
	// +kubebuilder:default="30s"
	// +optional
	AgentTimeout metav1.Duration `json:"agentTimeout,omitempty"`

	// MaxConcurrentShrinks limits how many of the selected pods shrink at once.
	// +kubebuilder:default=1
	// +kubebuilder:validation:Minimum=1
	// +optional
	MaxConcurrentShrinks int32 `json:"maxConcurrentShrinks,omitempty"`

	// CPUBudgetPercent spaces shrinks so that their estimated CPU cost stays under this percentage
	// of what the service itself uses, or under 1 millicore if that is more. The estimate includes
	// faulting the memory in again. The real cost can be higher. 0 turns this off.
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=100
	// +optional
	CPUBudgetPercent int32 `json:"cpuBudgetPercent,omitempty"`

	// Strategy is Reactive or Learned.
	// +kubebuilder:default=Reactive
	// +optional
	Strategy Strategy `json:"strategy,omitempty"`

	// BreakEven is how long memory must stay unused for a shrink to be worth its price. Learned uses it
	// to choose when to shrink. The default is the cooldown.
	// +kubebuilder:validation:XValidation:rule="duration(self) >= duration('1s')",message="breakEven must be a duration of at least 1s"
	// +optional
	BreakEven *metav1.Duration `json:"breakEven,omitempty"`

	// Guard stops saving memory while a service objective is missed.
	// +optional
	Guard *Guard `json:"guard,omitempty"`

	// Paused stops new shrinks. Pods keep their size and still grow when they need to. The
	// annotation reclaim.dev/paused: "true" does the same for one pod.
	// +optional
	Paused bool `json:"paused,omitempty"`

	// AgentPort is the sidecar's gRPC port.
	// +kubebuilder:default=9443
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=65535
	// +optional
	AgentPort int32 `json:"agentPort,omitempty"`
}

// Guard is an objective, read from the Prometheus server the operator was given.
type Guard struct {
	// Query is a PromQL expression that returns one number, such as a latency quantile or an error rate.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=2048
	Query string `json:"query"`
	// Max is the largest acceptable value. Above it every pod of the policy gets its original size back
	// and nothing shrinks for 5 minutes, or for twice as long as last time if it is missed again soon.
	Max resource.Quantity `json:"max"`
}

// GuardStatus is what the operator remembers about an objective across restarts.
type GuardStatus struct {
	// State is Closed if the objective is met, Open if it was missed, and Blind if it cannot be read.
	State string `json:"state"`
	// Until is when shrinks may start again after a miss.
	// +optional
	Until *metav1.Time `json:"until,omitempty"`
	// HoldSeconds is how long the latest wait was. The next one may be twice as long.
	// +optional
	HoldSeconds int64 `json:"holdSeconds,omitempty"`
}

// PodState is what the operator remembers about one pod across restarts.
type PodState struct {
	Name string `json:"name"`
	UID  string `json:"uid"`
	// Phase of the shrink state machine, or Refused.
	Phase string `json:"phase"`
	// Reason explains the phase in one word; Message in a sentence.
	// +optional
	Reason string `json:"reason,omitempty"`
	// +optional
	Message string `json:"message,omitempty"`
	// Since is when the phase began, and NotBefore when it may end.
	// +optional
	Since *metav1.Time `json:"since,omitempty"`
	// +optional
	NotBefore *metav1.Time `json:"notBefore,omitempty"`
	// Request is the container's memory request.
	// +optional
	Request *resource.Quantity `json:"request,omitempty"`
	// Target is the request the operator is moving to, or would move to in Observe mode.
	// +optional
	Target *resource.Quantity `json:"target,omitempty"`
	// Previous is restored if a shrink is not applied.
	// +optional
	Previous *resource.Quantity `json:"previous,omitempty"`
	// Growing is true while a growth is being applied.
	// +optional
	Growing bool `json:"growing,omitempty"`
	// Reclaimable is what a purge could free.
	// +optional
	Reclaimable *resource.Quantity `json:"reclaimable,omitempty"`
	// Decision is the latest resize and the evidence for it, in one sentence.
	// +optional
	Decision string `json:"decision,omitempty"`
	// DecidedAt is when it was made.
	// +optional
	DecidedAt *metav1.Time `json:"decidedAt,omitempty"`
	// GrowthCause is the most likely reason for growing usage. It is evidence to follow up, not proof.
	// +optional
	GrowthCause string `json:"growthCause,omitempty"`
	// GrowthConfidencePercent is how clear the trend is and how much of the growth it explains.
	// +optional
	GrowthConfidencePercent int32 `json:"growthConfidencePercent,omitempty"`
	// GrowthPerHour is the present rate of that growth.
	// +optional
	GrowthPerHour *resource.Quantity `json:"growthPerHour,omitempty"`
	// Failures in a row; sets the backoff.
	// +optional
	Failures int32 `json:"failures,omitempty"`
	// ShrunkAt and Regrowths detect oscillation and lengthen the cooldown. A growth clears ShrunkAt.
	// +optional
	ShrunkAt *metav1.Time `json:"shrunkAt,omitempty"`
	// +optional
	Regrowths int32 `json:"regrowths,omitempty"`
	// Restarts of the container that were dealt with. After an OOM kill that means memory was given back.
	// +optional
	Restarts *int32 `json:"restarts,omitempty"`
	// ShrinkAfter is when cpuBudgetPercent allows the next shrink.
	// +optional
	ShrinkAfter *metav1.Time `json:"shrinkAfter,omitempty"`
	// OriginalRequest and OriginalLimit are restored when the policy is deleted.
	// +optional
	OriginalRequest *resource.Quantity `json:"originalRequest,omitempty"`
	// +optional
	OriginalLimit *resource.Quantity `json:"originalLimit,omitempty"`
	// LimitManaged is saved before limitPolicy Follow first changes the container's limit. Without it the
	// limit is somebody else's choice and stays as it is, also when the original request is restored.
	// +optional
	LimitManaged bool `json:"limitManaged,omitempty"`
}

// ReclaimPolicyStatus reports progress.
type ReclaimPolicyStatus struct {
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
	// Pods matched by the selector.
	// +optional
	MatchedPods int32 `json:"matchedPods"`
	// ManagedPods are matched, supported and connected.
	// +optional
	ManagedPods int32 `json:"managedPods"`
	// ReservedSaved is the total by which requests are below their original values.
	// +optional
	ReservedSaved *resource.Quantity `json:"reservedSaved,omitempty"`
	// Guard is the state of the objective, if there is one.
	// +optional
	Guard *GuardStatus `json:"guard,omitempty"`
	// +optional
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`
	// +optional
	// +listType=map
	// +listMapKey=name
	Pods []PodState `json:"pods,omitempty"`
}

// ReclaimPolicy shrinks and grows the memory of selected pods in place.
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:shortName=rp
// +kubebuilder:printcolumn:name="Mode",type=string,JSONPath=`.spec.mode`
// +kubebuilder:printcolumn:name="Matched",type=integer,JSONPath=`.status.matchedPods`
// +kubebuilder:printcolumn:name="Managed",type=integer,JSONPath=`.status.managedPods`
// +kubebuilder:printcolumn:name="Saved",type=string,JSONPath=`.status.reservedSaved`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type ReclaimPolicy struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec ReclaimPolicySpec `json:"spec"`
	// +optional
	Status ReclaimPolicyStatus `json:"status,omitempty"`
}

// ReclaimPolicyList is a list of ReclaimPolicy.
// +kubebuilder:object:root=true
type ReclaimPolicyList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []ReclaimPolicy `json:"items"`
}
