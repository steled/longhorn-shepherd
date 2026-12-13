package balance

import (
	"cmp"
	"slices"

	longhorn "github.com/longhorn/longhorn-manager/k8s/pkg/apis/longhorn/v1beta2"
)

// replicasWhileMoving is the replica count of a volume whose new replica is being built.
const replicasWhileMoving = replicasPerVolume + 1

// Action is the next write of a move that has been started.
type Action string

const (
	// ActionScaleDown sets the volume back to two replicas.
	ActionScaleDown Action = "ScaleDown"
	// ActionDeleteReplica deletes the replica on the source node.
	ActionDeleteReplica Action = "DeleteReplica"
	// ActionFinish removes the mark from the moved volume.
	ActionFinish Action = "Finish"
	// ActionAbort gives the move up: two replicas, no mark.
	ActionAbort Action = "Abort"
)

// Step is one write of a move in progress.
type Step struct {
	Action       Action
	Volume, From string
	// Replica is set for ActionDeleteReplica.
	Replica string
}

// nextStep returns what to do next with a volume that is marked as being moved
// away from a node. The state is read from the objects only, so it is the same
// after a restart. Nothing is returned while waiting.
func nextStep(s State, v longhorn.Volume, from string) Result {
	wait := func(format string, args ...any) Result {
		res := because(ReasonMoveInProgress, "moving volume %s away from node %s: "+format,
			append([]any{v.Name, from}, args...)...)
		res.Moving = v.Name
		return res
	}
	do := func(action Action, replica, what string) Result {
		res := wait("%s", what)
		res.Step = &Step{Action: action, Volume: v.Name, From: from, Replica: replica}
		return res
	}

	if _, problem := nodesStableSince(s.KubeNodes, s.Nodes); problem != "" {
		return wait("waiting, %s", problem)
	}
	if problem := unsafeSetting(s.Settings); problem != "" {
		return wait("waiting, %s", problem)
	}
	if v.Status.State != longhorn.VolumeStateAttached {
		return wait("waiting, the volume is %s", v.Status.State)
	}

	var replicas []longhorn.Replica
	for _, r := range s.Replicas {
		if r.Spec.VolumeName == v.Name {
			replicas = append(replicas, r)
		}
	}
	healthy := healthyReplicas(v.Name, replicas, s.Engines)
	nodes := map[string]bool{}
	for _, node := range healthy {
		nodes[node] = true
	}
	isHealthy := v.Status.Robustness == longhorn.VolumeRobustnessHealthy

	switch v.Spec.NumberOfReplicas {
	case replicasWhileMoving:
		if schedulingFailed(v) && !unsettled(replicas, healthy) && len(nodes) >= replicasPerVolume {
			return do(ActionAbort, "", "no node can take the new replica")
		}
		if isHealthy && len(nodes) >= replicasWhileMoving {
			return do(ActionScaleDown, "", "the new replica is healthy")
		}
		return wait("waiting for the new replica")

	case replicasPerVolume:
		if !isHealthy {
			return wait("waiting for the volume to be healthy")
		}
		var onSource []string
		for _, r := range replicas {
			// Longhorn's finalizer keeps a deleted replica around for a while.
			if r.Spec.NodeID == from && r.DeletionTimestamp != nil {
				return wait("waiting for the source replica to be removed")
			}
			if r.Spec.NodeID == from {
				onSource = append(onSource, r.Name)
			}
		}
		others := len(nodes)
		if nodes[from] {
			others--
		}
		switch {
		case len(onSource) == 0:
			if others >= replicasPerVolume {
				return do(ActionFinish, "", "the source replica is gone")
			}
		case others >= replicasPerVolume:
			// A healthy replica first; leftovers that failed follow one by one.
			slices.SortFunc(onSource, compareHealthyFirst(healthy))
			return do(ActionDeleteReplica, onSource[0], "removing the source replica")
		case nodes[from] && len(nodes) == replicasPerVolume && !unsettled(replicas, healthy):
			return do(ActionAbort, "", "the new replica is gone")
		}
		return wait("waiting for two healthy replicas on other nodes")

	default:
		return do(ActionAbort, "", "the replica count was changed by somebody else")
	}
}

func compareHealthyFirst(healthy map[string]string) func(a, b string) int {
	rank := func(name string) int {
		if _, ok := healthy[name]; ok {
			return 0
		}
		return 1
	}
	return func(a, b string) int {
		if d := rank(a) - rank(b); d != 0 {
			return d
		}
		return cmp.Compare(a, b)
	}
}

// healthyReplicas returns the node of every replica that holds current data:
// running, rebuilt and read/write in the volume's engine. A replica that is to be
// evicted does not count: Longhorn deletes it on its own.
func healthyReplicas(volume string, replicas []longhorn.Replica, engines []longhorn.Engine) map[string]string {
	var modes []map[string]longhorn.ReplicaMode
	for _, e := range engines {
		if e.Spec.VolumeName == volume {
			modes = append(modes, e.Status.ReplicaModeMap)
		}
	}
	healthy := map[string]string{}
	if len(modes) != 1 {
		// During a migration or an engine upgrade nothing is certain.
		return healthy
	}
	for _, r := range replicas {
		if r.DeletionTimestamp == nil && !r.Spec.EvictionRequested && r.Spec.NodeID != "" && r.Spec.HealthyAt != "" && r.Spec.FailedAt == "" &&
			r.Status.CurrentState == longhorn.InstanceStateRunning && modes[0][r.Name] == longhorn.ReplicaModeRW {
			healthy[r.Name] = r.Spec.NodeID
		}
	}
	return healthy
}

// unsettled reports whether a replica is not known to be healthy, but may
// become it.
func unsettled(replicas []longhorn.Replica, healthy map[string]string) bool {
	return slices.ContainsFunc(replicas, func(r longhorn.Replica) bool {
		_, ok := healthy[r.Name]
		return !ok && r.Spec.NodeID != "" && r.Spec.FailedAt == ""
	})
}

// schedulingFailed reports whether Longhorn found no node for a new replica.
// It checks that before creating one, so there may be no replica to see.
func schedulingFailed(v longhorn.Volume) bool {
	return slices.ContainsFunc(v.Status.Conditions, func(c longhorn.Condition) bool {
		return c.Type == longhorn.VolumeConditionTypeScheduled && c.Status == longhorn.ConditionStatusFalse &&
			c.Reason == longhorn.VolumeConditionReasonReplicaSchedulingFailure
	})
}
