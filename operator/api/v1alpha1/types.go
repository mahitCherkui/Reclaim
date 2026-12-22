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

	// LimitFixed keeps the limit at maxMemory and moves only the request.
	LimitFixed LimitPolicy = "Fixed"
	// LimitFollow keeps the limit equal to the request.
	LimitFollow LimitPolicy = "Follow"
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

	// MaxMemory is the highest request, and the limit when limitPolicy is Fixed.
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
	// +kubebuilder:default="5m"
	// +optional
	Window metav1.Duration `json:"window,omitempty"`

	// Cooldown is the wait after any resize before the next shrink. Agents refuse to purge more
	// often than every 5 seconds.
	// +kubebuilder:validation:XValidation:rule="duration(self) >= duration('5s')",message="cooldown must be at least 5s"
	// +kubebuilder:default="2m"
	// +optional
	Cooldown metav1.Duration `json:"cooldown,omitempty"`

	// ResizeTimeout is how long a shrink may stay unapplied before it is undone.
	// +kubebuilder:default="60s"
	// +optional
	ResizeTimeout metav1.Duration `json:"resizeTimeout,omitempty"`

	// AgentTimeout is how long an agent may be unreachable before a shrunk pod gets maxMemory back.
	// +kubebuilder:default="30s"
	// +optional
	AgentTimeout metav1.Duration `json:"agentTimeout,omitempty"`

	// MaxConcurrentShrinks limits how many of the selected pods shrink at once.
	// +kubebuilder:default=1
	// +kubebuilder:validation:Minimum=1
	// +optional
	MaxConcurrentShrinks int32 `json:"maxConcurrentShrinks,omitempty"`

	// AgentPort is the sidecar's gRPC port.
	// +kubebuilder:default=9443
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=65535
	// +optional
	AgentPort int32 `json:"agentPort,omitempty"`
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
	// Failures in a row; sets the backoff.
	// +optional
	Failures int32 `json:"failures,omitempty"`
	// ShrunkAt and Regrowths detect oscillation and lengthen the cooldown.
	// +optional
	ShrunkAt *metav1.Time `json:"shrunkAt,omitempty"`
	// +optional
	Regrowths int32 `json:"regrowths,omitempty"`
	// OriginalRequest and OriginalLimit are restored when the policy is deleted.
	// +optional
	OriginalRequest *resource.Quantity `json:"originalRequest,omitempty"`
	// +optional
	OriginalLimit *resource.Quantity `json:"originalLimit,omitempty"`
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
