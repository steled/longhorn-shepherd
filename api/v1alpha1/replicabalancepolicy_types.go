package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// ReplicaBalancePolicySpec defines how Longhorn replicas are to be balanced across nodes.
type ReplicaBalancePolicySpec struct {
	// dryRun only reports the next move without changing any Longhorn object.
	// This version of the operator supports nothing else.
	// +kubebuilder:default=true
	// +kubebuilder:validation:XValidation:rule="self",message="only dryRun: true is supported"
	// +optional
	DryRun *bool `json:"dryRun,omitempty"`

	// stabilizationWindow is how long all nodes must have been Ready and schedulable.
	// +kubebuilder:default="30m"
	// +kubebuilder:validation:Type=string
	// +kubebuilder:validation:Pattern=`^([0-9]+(\.[0-9]+)?(s|m|h))+$`
	// +optional
	StabilizationWindow *metav1.Duration `json:"stabilizationWindow,omitempty"`

	// maxSkew is the tolerated difference in replica count between nodes.
	// +kubebuilder:default=1
	// +kubebuilder:validation:Minimum=1
	// +optional
	MaxSkew int32 `json:"maxSkew,omitempty"`

	// maxConcurrentMoves limits how many volumes are moved at once.
	// This version of the operator supports only 1.
	// +kubebuilder:default=1
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=1
	// +optional
	MaxConcurrentMoves int32 `json:"maxConcurrentMoves,omitempty"`
}

// NodeReplicas is the number of replicas of attached volumes running on a node.
type NodeReplicas struct {
	Name     string `json:"name"`
	Replicas int32  `json:"replicas"`
}

// PlannedMove is the next replica move.
type PlannedMove struct {
	Volume string `json:"volume"`
	From   string `json:"from"`
	To     string `json:"to"`
}

// ConditionMovePlanned is True while status.plannedMove is set. Its reason says
// why no move is planned otherwise.
const ConditionMovePlanned = "MovePlanned"

// ReplicaBalancePolicyStatus is the last observed distribution and plan.
type ReplicaBalancePolicyStatus struct {
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// +listType=map
	// +listMapKey=name
	// +optional
	Nodes []NodeReplicas `json:"nodes,omitempty"`

	// +optional
	PlannedMove *PlannedMove `json:"plannedMove,omitempty"`

	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Cluster
// +kubebuilder:validation:XValidation:rule="self.metadata.name == 'default'",message="the only allowed name is 'default'"
// +kubebuilder:printcolumn:name="Reason",type=string,JSONPath=`.status.conditions[?(@.type=="MovePlanned")].reason`
// +kubebuilder:printcolumn:name="Volume",type=string,JSONPath=`.status.plannedMove.volume`
// +kubebuilder:printcolumn:name="From",type=string,JSONPath=`.status.plannedMove.from`
// +kubebuilder:printcolumn:name="To",type=string,JSONPath=`.status.plannedMove.to`

// ReplicaBalancePolicy balances Longhorn replicas across all nodes of the cluster.
type ReplicaBalancePolicy struct {
	metav1.TypeMeta `json:",inline"`

	// +optional
	metav1.ObjectMeta `json:"metadata,omitzero"`

	// +kubebuilder:default={}
	// +optional
	Spec ReplicaBalancePolicySpec `json:"spec"`

	// +optional
	Status ReplicaBalancePolicyStatus `json:"status,omitzero"`
}

// +kubebuilder:object:root=true

// ReplicaBalancePolicyList contains a list of ReplicaBalancePolicy.
type ReplicaBalancePolicyList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitzero"`
	Items           []ReplicaBalancePolicy `json:"items"`
}

func init() {
	SchemeBuilder.Register(func(s *runtime.Scheme) error {
		s.AddKnownTypes(SchemeGroupVersion, &ReplicaBalancePolicy{}, &ReplicaBalancePolicyList{})
		return nil
	})
}
