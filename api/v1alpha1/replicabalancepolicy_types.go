package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// ReplicaBalancePolicySpec defines how Longhorn replicas are to be balanced across nodes.
type ReplicaBalancePolicySpec struct {
	// dryRun only reports the next move without changing any Longhorn object. A
	// move that is already in progress is paused.
	// +kubebuilder:default=true
	// +optional
	DryRun *bool `json:"dryRun,omitempty"`

	// stabilizationWindow is how long all nodes must have been Ready and
	// schedulable, and how long the imbalance must have lasted, before a move starts.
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

	// moveTimeout is how long after its start a move is given up if the new replica
	// is still not healthy. 0s means no limit.
	// +kubebuilder:default="4h"
	// +kubebuilder:validation:Type=string
	// +kubebuilder:validation:Pattern=`^([0-9]+(\.[0-9]+)?(s|m|h))+$`
	// +optional
	MoveTimeout *metav1.Duration `json:"moveTimeout,omitempty"`

	// maintenance makes Longhorn wait longer for the replicas of a cordoned node.
	// Without it, Longhorn's timeouts are not touched.
	// +optional
	Maintenance *MaintenanceSpec `json:"maintenance,omitempty"`
}

// MaintenanceSpec says how long Longhorn waits while a node is cordoned.
type MaintenanceSpec struct {
	// replenishmentWaitInterval is how long Longhorn waits for a lost replica
	// before it builds a new one, while a node is cordoned.
	// +kubebuilder:default="1h"
	// +kubebuilder:validation:Type=string
	// +kubebuilder:validation:Pattern=`^([0-9]+(\.[0-9]+)?(s|m|h))+$`
	// +optional
	ReplenishmentWaitInterval *metav1.Duration `json:"replenishmentWaitInterval,omitempty"`

	// maxDuration is how long after the cordon Longhorn's values are restored
	// even if the node has not returned.
	// +kubebuilder:default="4h"
	// +kubebuilder:validation:Type=string
	// +kubebuilder:validation:Pattern=`^([0-9]+(\.[0-9]+)?(s|m|h))+$`
	// +optional
	MaxDuration *metav1.Duration `json:"maxDuration,omitempty"`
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

// ConditionMaintenance is True while Longhorn's timeouts are raised or, in a dry
// run, would be. It is only set if the maintenance mode is on.
const ConditionMaintenance = "Maintenance"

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
