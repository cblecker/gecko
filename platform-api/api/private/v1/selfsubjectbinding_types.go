package v1

import metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

// SelfSubjectBinding is a read-only, derived view of one RoleBinding bound
// to the calling user. The server resolves the referenced Role or
// PlatformRole and inlines its permissions, so callers can discover their
// effective access without read access to Role or RoleBinding objects.
// Only effective bindings are served: a binding whose policy failed to
// install (missing role, unsupported roleRef, empty role, unknown
// permission, invalid conditions) grants nothing and does not appear.
// The caller sees only their own bindings, and there is no way to
// enumerate another principal's. Read verbs only.
//
// Entries come from the serving API server's authorization snapshot: they
// reflect exactly the RoleBindings the server enforces, from the same
// build as the Cedar policy set, and update when the authorization policy
// is reloaded.
//
// metadata.name is the RoleBinding's name; metadata.namespace is the
// namespace whose access the binding grants.
//
// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Cluster
// +kubebuilder:subresource:status
// +orlop:public-verbs: list
type SelfSubjectBinding struct {
	metav1.TypeMeta `json:",inline"`
	// +optional
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// +orlop:public
	// +required
	Spec SelfSubjectBindingSpec `json:"spec"`

	// +orlop:public
	// +optional
	Status SelfSubjectBindingStatus `json:"status,omitempty"`
}

// SelfSubjectBindingList is a list of SelfSubjectBinding resources.
//
// +kubebuilder:object:root=true
type SelfSubjectBindingList struct {
	metav1.TypeMeta `json:",inline"`
	// +optional
	metav1.ListMeta `json:"metadata,omitempty"`

	// +orlop:public
	// +optional
	// +listType=atomic
	// +kubebuilder:validation:MaxItems=10000
	Items []SelfSubjectBinding `json:"items,omitempty"`
}

// SelfSubjectBindingSpec mirrors the bound RoleBinding's spec as stored.
//
//nolint:kubeapilinter // conditions are authorization requirements, not status conditions; the binding conditions contract applies.
type SelfSubjectBindingSpec struct {
	// +orlop:public
	// +required
	RoleRef RoleRef `json:"roleRef"`

	// conditions are the binding's authorization requirements, verbatim.
	// Empty or omitted conditions add no restriction. Requirements are
	// ANDed, including repeated keys. Matching semantics are defined by
	// the RoleBinding conditions contract; name requirements match the
	// target object's metadata.name at authorization time, region
	// requirements match the target object's region (a Cluster's
	// spec.platform.gcp.region, a NodePool's zone-derived region). For
	// resources without a region attribute a region requirement fails
	// closed.
	// +orlop:public
	// +optional
	// +listType=atomic
	// +kubebuilder:validation:MaxItems=4096
	Conditions []RoleBindingRequirement `json:"conditions,omitempty"`
}

// SelfSubjectBindingStatus carries what the server worked out for the
// binding: the complete permission set it grants.
type SelfSubjectBindingStatus struct {
	// permissions is the complete permission set of the referenced role.
	// The entry is served only when the server enforces the binding, so
	// every listed permission is a live grant (subject to conditions).
	// +orlop:public
	// +required
	// +listType=set
	// +kubebuilder:validation:MaxItems=10000
	Permissions []string `json:"permissions"`
}

func init() {
	register(&SelfSubjectBinding{}, &SelfSubjectBindingList{})
}
