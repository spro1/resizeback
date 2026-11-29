package v1alpha1

import (
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// ---- ResizePolicy: what to propose, by which rules, how often

type ResizePolicySpec struct {
	// Empty selects every Deployment, StatefulSet and DaemonSet in the namespace.
	Selector metav1.LabelSelector `json:"selector,omitempty"`
	// Five-field cron expression. The policy also runs once right after it is created.
	Schedule    string          `json:"schedule"`
	Thresholds  Thresholds      `json:"thresholds,omitempty"`
	Bounds      Bounds          `json:"bounds,omitempty"`
	Limits      LimitsPolicy    `json:"limits,omitempty"`
	PullRequest PullRequestSpec `json:"pullRequest,omitempty"`
}

type Thresholds struct {
	// Changes smaller than this are ignored. Default 15.
	// +kubebuilder:validation:Minimum=0
	MinChangePercent *int32 `json:"minChangePercent,omitempty"`
	// Cap on a single CPU decrease. Default 50.
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=100
	MaxDecreasePercent *int32 `json:"maxDecreasePercent,omitempty"`
	// Cap on a single memory decrease. Default 25, or maxDecreasePercent if that is smaller.
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=100
	MaxMemoryDecreasePercent *int32 `json:"maxMemoryDecreasePercent,omitempty"`
	// Workloads whose VPA is younger than this many days are skipped. Default 7.
	// +kubebuilder:validation:Minimum=0
	MinObservationDays *int32 `json:"minObservationDays,omitempty"`
}

type Bounds struct {
	CPU    Bound `json:"cpu,omitempty"`
	Memory Bound `json:"memory,omitempty"`
}

type Bound struct {
	Min *resource.Quantity `json:"min,omitempty"`
}

type LimitsPolicy struct {
	// requestsOnly (default): a limit moves only when it was equal to the request or the
	// new request would exceed it. keepRatio: limits always scale with requests.
	// +kubebuilder:validation:Enum=requestsOnly;keepRatio
	Strategy string `json:"strategy,omitempty"`
}

type PullRequestSpec struct {
	// How workloads share a pull request. application (default) groups by the CD application
	// that owns them and falls back to one pull request per workload.
	// +kubebuilder:validation:Enum=application;namespace;workload
	GroupBy string `json:"groupBy,omitempty"`
	// Labels to put on the pull request. They must exist in the repository.
	Labels []string `json:"labels,omitempty"`
	// After a person closes a pull request, do not propose again for this many days. Default 30.
	// +kubebuilder:validation:Minimum=0
	SnoozeOnCloseDays *int32 `json:"snoozeOnCloseDays,omitempty"`
	// Do everything except push and open the pull request; the result is recorded in
	// ResizeProposals with phase DryRun.
	DryRun bool `json:"dryRun,omitempty"`
}

type ResizePolicyStatus struct {
	LastRunTime *metav1.Time `json:"lastRunTime,omitempty"`
	// The spec generation the last run used. A changed spec runs right away.
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
	// Summary of the last run.
	Message string `json:"message,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Schedule",type=string,JSONPath=`.spec.schedule`
// +kubebuilder:printcolumn:name="LastRun",type=date,JSONPath=`.status.lastRunTime`
// +kubebuilder:printcolumn:name="Message",type=string,JSONPath=`.status.message`
type ResizePolicy struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              ResizePolicySpec   `json:"spec"`
	Status            ResizePolicyStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true
type ResizePolicyList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []ResizePolicy `json:"items"`
}

// ---- SourceBinding: where one workload comes from

const (
	// DiscoveredByLabel names the resolver that created a SourceBinding.
	// Bindings written by hand have no such label, or the value "manual".
	DiscoveredByLabel = "resizeback.io/discovered-by"
	// ApplicationLabel names the CD application that owns the workload. Used for grouping.
	ApplicationLabel = "resizeback.io/application"
)

type SourceBindingSpec struct {
	TargetRef TargetRef `json:"targetRef"`
	Git       GitSource `json:"git"`
	// Application directory in the repository. A Chart.yaml there means Helm, a
	// kustomization file means Kustomize, anything else plain manifests.
	Path string `json:"path,omitempty"`
	// Render settings when the directory is a Helm chart.
	Helm *HelmSource `json:"helm,omitempty"`
	// Values keys given by hand, for when detection fails or is wrong.
	Containers []ContainerBinding `json:"containers,omitempty"`
}

type TargetRef struct {
	// +kubebuilder:validation:Enum=Deployment;StatefulSet;DaemonSet
	Kind string `json:"kind"`
	Name string `json:"name"`
}

type GitSource struct {
	// +kubebuilder:validation:Pattern=`^https://`
	RepoURL string `json:"repoURL"`
	// Branch that pull requests target. Empty means the repository's default branch.
	Revision string `json:"revision,omitempty"`
}

type HelmSource struct {
	// Workload names depend on the release name, so it must match the real deployment.
	ReleaseName string `json:"releaseName,omitempty"`
	// Relative to path (or to the repository with a leading /). Later files win and the
	// last one is edited. Empty means the chart's values.yaml.
	ValueFiles []string `json:"valueFiles,omitempty"`
}

type ContainerBinding struct {
	Name string `json:"name"`
	// For example: api.resources
	ResourcesPath string `json:"resourcesPath"`
}

type SourceBindingStatus struct {
	// A single Ready condition. Failure reasons: KeyRequired, Unsupported, Error.
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Target",type=string,JSONPath=`.spec.targetRef.name`
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].status`
// +kubebuilder:printcolumn:name="Reason",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].reason`
type SourceBinding struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              SourceBindingSpec   `json:"spec"`
	Status            SourceBindingStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true
type SourceBindingList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []SourceBinding `json:"items"`
}

// ---- ResizeProposal: the latest proposal for one workload and its pull request

type ResizeProposalSpec struct {
	SourceBindingRef string           `json:"sourceBindingRef"`
	Changes          []ProposedChange `json:"changes"`
}

type ProposedChange struct {
	Container string `json:"container"`
	// requests.cpu, requests.memory, limits.cpu or limits.memory
	Field string `json:"field"`
	From  string `json:"from,omitempty"`
	To    string `json:"to"`
}

const (
	PhasePROpen = "PROpen"
	PhaseMerged = "Merged"
	PhaseClosed = "Closed"
	PhaseDryRun = "DryRun"
)

type ResizeProposalStatus struct {
	// +kubebuilder:validation:Enum=PROpen;Merged;Closed;DryRun
	Phase          string       `json:"phase,omitempty"`
	PullRequestURL string       `json:"pullRequestURL,omitempty"`
	ClosedTime     *metav1.Time `json:"closedTime,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=`.status.phase`
// +kubebuilder:printcolumn:name="PR",type=string,JSONPath=`.status.pullRequestURL`
type ResizeProposal struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              ResizeProposalSpec   `json:"spec"`
	Status            ResizeProposalStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true
type ResizeProposalList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []ResizeProposal `json:"items"`
}
