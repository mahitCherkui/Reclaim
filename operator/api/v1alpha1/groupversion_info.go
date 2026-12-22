// Package v1alpha1 defines the ReclaimPolicy API.
// +kubebuilder:object:generate=true
// +groupName=reclaim.dev
package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// GroupVersion identifies this API.
var GroupVersion = schema.GroupVersion{Group: "reclaim.dev", Version: "v1alpha1"}

// AddToScheme registers the types.
func AddToScheme(s *runtime.Scheme) error {
	s.AddKnownTypes(GroupVersion, &ReclaimPolicy{}, &ReclaimPolicyList{})
	metav1.AddToGroupVersion(s, GroupVersion)
	return nil
}
