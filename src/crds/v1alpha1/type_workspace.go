package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// ╭────────────────╮
// │ CRD: Workspace │
// ╰────────────────╯

// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object
type WorkspaceList struct {
	metav1.TypeMeta `json:",inline"`

	metav1.ListMeta `json:"metadata"`

	Items []Workspace `json:"items"`
}

// A mogenius `Workspace` resource contains references to all resources included
// in a workspace. In addition it contains a human-readable name for the workspace.
//
// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Display Name",type=string,JSONPath=`.spec.name`
// +kubebuilder:printcolumn:name="Dashboard",type=string,JSONPath=`.spec.dashboardRef`
// +kubebuilder:printcolumn:name="Vibe Coding",type=boolean,JSONPath=`.spec.vibeCoding`
// +kubebuilder:printcolumn:name="Resources Valid",type=string,JSONPath=`.status.conditions[?(@.type=="ResourcesValid")].status`
// +kubebuilder:printcolumn:name="Dashboard Valid",type=string,JSONPath=`.status.conditions[?(@.type=="DashboardRefValid")].status`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type Workspace struct {
	metav1.TypeMeta `json:",inline"`

	metav1.ObjectMeta `json:"metadata"`

	Spec WorkspaceSpec `json:"spec"`

	Status WorkspaceStatus `json:"status,omitempty"`
}

type WorkspaceSpec struct {
	Name string `json:"name,omitempty"`

	Resources []WorkspaceResourceIdentifier `json:"resources,omitempty"`

	// DashboardRef optionally references a WorkspaceDashboard (by name, in the
	// same namespace) that configures which resource types the workspace
	// dashboard shows. When empty, the dashboard falls back to the built-in
	// default (Deployments, StatefulSets, DaemonSets).
	DashboardRef string `json:"dashboardRef,omitempty"`

	// VibeCoding marks the workspace as a vibe-coding team. The operator only
	// stores it; the platform evaluates it (members who are not organization
	// admins or editors count as viewers in such a workspace).
	VibeCoding bool `json:"vibeCoding,omitempty"`
}

func NewWorkspaceSpec(displayName string, resources []WorkspaceResourceIdentifier, dashboardRef string, vibeCoding bool) WorkspaceSpec {
	return WorkspaceSpec{
		Name:         displayName,
		Resources:    resources,
		DashboardRef: dashboardRef,
		VibeCoding:   vibeCoding,
	}
}

type WorkspaceResourceIdentifier struct {
	// target entity identifier (name)
	Id string `json:"id,omitempty"`

	// allowed values: "namespace", "helm", "argocd", "flux"
	// Type=="flux": Id is "<Kind>/<name>" of the Flux custom resource
	// (e.g. "Kustomization/podinfo")
	Type string `json:"type,omitempty"`

	// Type=="namespace": unused
	// Type=="helm": namespace in which the chart was installed
	// Type=="argocd": namespace in which the application was installed
	// Type=="flux": namespace of the Flux custom resource
	Namespace string `json:"namespace,omitempty"`
}

// WorkspaceConditionResourcesValid reports whether all resources referenced by
// the workspace (namespaces, helm releases) exist in the cluster.
const WorkspaceConditionResourcesValid = "ResourcesValid"

// WorkspaceConditionDashboardRefValid reports whether the WorkspaceDashboard
// referenced by spec.dashboardRef exists. The workspace reconciler owns this
// condition; the K8s API server cannot enforce cross-object references itself.
const WorkspaceConditionDashboardRefValid = "DashboardRefValid"

type WorkspaceStatus struct {
	// Conditions reports the results of the reconciler's integrity checks.
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}
