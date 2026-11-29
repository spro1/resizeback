// Package v1alpha1 contains the resizeback.io API group.
// +kubebuilder:object:generate=true
// +groupName=resizeback.io
package v1alpha1

import (
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/scheme"
)

var (
	GroupVersion  = schema.GroupVersion{Group: "resizeback.io", Version: "v1alpha1"}
	SchemeBuilder = &scheme.Builder{GroupVersion: GroupVersion}
	AddToScheme   = SchemeBuilder.AddToScheme
)

func init() {
	SchemeBuilder.Register(&ResizePolicy{}, &ResizePolicyList{}, &SourceBinding{}, &SourceBindingList{}, &ResizeProposal{}, &ResizeProposalList{})
}
