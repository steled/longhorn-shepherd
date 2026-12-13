package balance

import (
	"cmp"
	"fmt"
	"slices"
	"time"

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
	m := move{volume: v, from: from}
	if at, err := time.Parse(time.RFC3339, v.Annotations[AnnotationMoveStarted]); err == nil && s.MoveTimeout > 0 {
		m.limit = s.MoveTimeout
		m.left = at.Add(s.MoveTimeout).Sub(s.Now)
	}

	if _, problem := nodesStableSince(s.KubeNodes, s.Nodes); problem != "" {
		return m.wait("waiting, %s", problem)
	}
	if problem := unsafeSetting(s.Settings); problem != "" {
		return m.wait("waiting, %s", problem)
	}
	if v.Status.State != longhorn.VolumeStateAttached {
		return m.wait("waiting, the volume is %s", v.Status.State)
	}

	for _, r := range s.Replicas {
		if r.Spec.VolumeName == v.Name {
			m.replicas = append(m.replicas, r)
		}
	}
	m.healthy = healthyReplicas(v.Name, m.replicas, s.Engines)
	m.nodes = map[string]bool{}
	for _, node := range m.healthy {
		m.nodes[node] = true
	}

	switch v.Spec.NumberOfReplicas {
	case replicasWhileMoving:
		return m.building()
	case replicasPerVolume:
		return m.removing()
	default:
		return m.do(ActionAbort, "", "the replica count was changed by somebody else")
	}
}

// move is a move in progress and what is known about its volume.
type move struct {
	volume   longhorn.Volume
	from     string
	replicas []longhorn.Replica
	// healthy maps the healthy replicas to their nodes, nodes holds those.
	healthy map[string]string
	nodes   map[string]bool
	// limit is zero for a move without one; left is the time until it is up.
	limit, left time.Duration
}

func (m move) timedOut() bool {
	return m.limit > 0 && m.left <= 0
}

func (m move) wait(format string, args ...any) Result {
	res := because(ReasonMoveInProgress, "moving volume %s away from node %s: "+format,
		append([]any{m.volume.Name, m.from}, args...)...)
	res.Moving = m.volume.Name
	res.RequeueAfter = max(m.left, 0)
	return res
}

func (m move) do(action Action, replica, what string) Result {
	res := m.wait("%s", what)
	res.Step = &Step{Action: action, Volume: m.volume.Name, From: m.from, Replica: replica}
	return res
}

// building is the next step while the volume wants a third replica.
func (m move) building() Result {
	isHealthy := m.volume.Status.Robustness == longhorn.VolumeRobustnessHealthy
	if schedulingFailed(m.volume) && !unsettled(m.replicas, m.healthy) && len(m.nodes) >= replicasPerVolume {
		return m.do(ActionAbort, "", "no node can take the new replica")
	}
	if isHealthy && len(m.nodes) >= replicasWhileMoving {
		return m.do(ActionScaleDown, "", "the new replica is healthy")
	}
	// Back to two replicas first, or Longhorn would replace the one removed.
	if m.timedOut() && len(m.nodes) >= replicasPerVolume {
		return m.do(ActionScaleDown, "", fmt.Sprintf("the new replica is not healthy after %s, giving up", m.limit))
	}
	return m.wait("waiting for the new replica")
}

// removing is the next step once the volume wants two replicas again.
func (m move) removing() Result {
	if m.volume.Status.Robustness != longhorn.VolumeRobustnessHealthy {
		return m.wait("waiting for the volume to be healthy")
	}
	var onSource []string
	for _, r := range m.replicas {
		// Longhorn's finalizer keeps a deleted replica around for a while.
		if r.Spec.NodeID == m.from && r.DeletionTimestamp != nil {
			return m.wait("waiting for the source replica to be removed")
		}
		if r.Spec.NodeID == m.from {
			onSource = append(onSource, r.Name)
		}
	}
	others := len(m.nodes)
	if m.nodes[m.from] {
		others--
	}
	// Only the source and one other replica are healthy.
	newMissing := m.nodes[m.from] && len(m.nodes) == replicasPerVolume

	switch {
	case len(onSource) == 0:
		if others >= replicasPerVolume {
			return m.do(ActionFinish, "", "the source replica is gone")
		}
	case others >= replicasPerVolume:
		// A healthy replica first; leftovers that failed follow one by one.
		slices.SortFunc(onSource, compareHealthyFirst(m.healthy))
		return m.do(ActionDeleteReplica, onSource[0], "removing the source replica")
	case newMissing && !unsettled(m.replicas, m.healthy):
		if m.timedOut() {
			return m.do(ActionAbort, "", fmt.Sprintf("the new replica was not healthy within %s", m.limit))
		}
		return m.do(ActionAbort, "", "the new replica is gone")
	case newMissing && m.timedOut():
		// Both old replicas are healthy, so the unfinished one holds nothing
		// that is needed.
		for _, r := range m.replicas {
			if _, ok := m.healthy[r.Name]; !ok && r.DeletionTimestamp == nil && r.Spec.NodeID != "" && r.Spec.FailedAt == "" {
				return m.do(ActionDeleteReplica, r.Name, "removing the unfinished replica")
			}
		}
	}
	return m.wait("waiting for two healthy replicas on other nodes")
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
