// Package balance decides which Longhorn replica should be moved next. It only
// reads the objects it is given and keeps no state, so a restarted operator
// reaches the same decision.
package balance

import (
	"cmp"
	"fmt"
	"slices"
	"time"

	longhorn "github.com/longhorn/longhorn-manager/k8s/pkg/apis/longhorn/v1beta2"
	corev1 "k8s.io/api/core/v1"
)

// AnnotationMoveFrom marks a volume the operator is moving and names the source
// node. It tells such a volume apart from one somebody else set to 3 replicas.
const AnnotationMoveFrom = "shepherd.steled.github.io/move-from"

// AnnotationMoveStarted holds when the move of a marked volume started.
const AnnotationMoveStarted = "shepherd.steled.github.io/move-started"

// replicasPerVolume is the only replica count the operator moves.
const replicasPerVolume = 2

// Reason says why a move is or is not planned.
type Reason string

const (
	ReasonMovePlanned       Reason = "MovePlanned"
	ReasonBalanced          Reason = "Balanced"
	ReasonMoveInProgress    Reason = "MoveInProgress"
	ReasonNodeNotReady      Reason = "NodeNotReady"
	ReasonStabilizing       Reason = "Stabilizing"
	ReasonRebuildInProgress Reason = "RebuildInProgress"
	ReasonVolumeNotHealthy  Reason = "VolumeNotHealthy"
	ReasonNoCandidate       Reason = "NoCandidate"

	ReasonTargetDiskNotSchedulable Reason = "TargetDiskNotSchedulable"
	ReasonUnsafeLonghornSetting    Reason = "UnsafeLonghornSetting"
)

// Reasons lists every Reason.
var Reasons = []Reason{
	ReasonMovePlanned, ReasonBalanced, ReasonMoveInProgress, ReasonNodeNotReady, ReasonStabilizing,
	ReasonRebuildInProgress, ReasonVolumeNotHealthy, ReasonNoCandidate, ReasonTargetDiskNotSchedulable,
	ReasonUnsafeLonghornSetting,
}

// State is everything a decision is based on.
type State struct {
	Now                 time.Time
	StabilizationWindow time.Duration
	MaxSkew             int
	// MoveTimeout is how long a move may take to get a healthy new replica.
	// Zero means no limit.
	MoveTimeout time.Duration
	// UnbalancedSince is when the skew last started to exceed MaxSkew. Zero
	// means now.
	UnbalancedSince time.Time
	// Aborted is when a move of a volume last failed. Such volumes are tried
	// after all others, so that one that cannot be moved does not stop the rest.
	Aborted map[string]time.Time

	KubeNodes []corev1.Node
	Nodes     []longhorn.Node
	Volumes   []longhorn.Volume
	Replicas  []longhorn.Replica
	Engines   []longhorn.Engine
	// Settings are Longhorn's global settings.
	Settings []longhorn.Setting
	// Maintenance is nil if the maintenance mode is off.
	Maintenance *Maintenance
}

// Move moves one replica of a volume from one node to another.
type Move struct {
	Volume, From, To string
}

// NodeCount is the number of replicas of attached volumes on a node.
type NodeCount struct {
	Node     string
	Replicas int
}

// Result is the outcome of Plan.
type Result struct {
	Reason  Reason
	Message string
	// Move is set if Reason is ReasonMovePlanned.
	Move *Move
	// Step is set if a move in progress needs a write.
	Step *Step
	// Moving is the volume of the move in progress, if there is one.
	Moving string
	// Unbalanced reports whether the skew exceeds MaxSkew.
	Unbalanced bool
	// Counts is sorted by node name and always set.
	Counts []NodeCount
	// RequeueAfter is set if time alone will change the result.
	RequeueAfter time.Duration
}

// Plan returns the next move, or why there is none.
func Plan(s State) Result {
	volumes := slices.Clone(s.Volumes)
	slices.SortFunc(volumes, func(a, b longhorn.Volume) int { return cmp.Compare(a.Name, b.Name) })

	// Volumes that are not detached: their replicas count and their health matters.
	active := map[string]bool{}
	for _, v := range volumes {
		if v.Status.State != longhorn.VolumeStateDetached {
			active[v.Name] = true
		}
	}
	placed, counts := placement(s.Nodes, s.Replicas, active)

	res := blocker(s, volumes, active)
	if res.Reason == "" {
		res = nextMove(s, volumes, active, placed, counts)
	}
	if res.Move != nil {
		if problem := unsafeSetting(s.Settings); problem != "" {
			res = because(ReasonUnsafeLonghornSetting, "%s", problem)
		} else {
			res = persisted(s, res)
		}
	}
	res.Counts = counts
	res.Unbalanced = skew(counts) > s.MaxSkew
	return res
}

// unsafeSetting describes the first global Longhorn setting that makes moving
// unsafe, or returns nothing. With auto-balance Longhorn deletes replicas on its
// own, so that both could delete one; with soft anti-affinity it may build the
// third replica next to another. A volume's own setting does not lift this.
func unsafeSetting(settings []longhorn.Setting) string {
	for _, want := range []struct {
		name   string
		values []string
	}{
		{"replica-auto-balance", []string{string(longhorn.ReplicaAutoBalanceDisabled), string(longhorn.ReplicaAutoBalanceIgnored)}},
		{"replica-soft-anti-affinity", []string{"false"}},
	} {
		i := slices.IndexFunc(settings, func(s longhorn.Setting) bool { return s.Name == want.name })
		if i < 0 {
			return fmt.Sprintf("Longhorn setting %s not found", want.name)
		}
		if !slices.Contains(want.values, settings[i].Value) {
			return fmt.Sprintf("Longhorn setting %s is %q, it has to be %q", want.name, settings[i].Value, want.values[0])
		}
	}
	return ""
}

// persisted holds a move back until the imbalance has lasted for the whole
// stabilization window, so that a volume that is detached for a moment does not
// start one.
func persisted(s State, res Result) Result {
	since := s.UnbalancedSince
	if since.IsZero() {
		since = s.Now
	}
	until := since.Add(s.StabilizationWindow)
	if !s.Now.Before(until) {
		return res
	}
	wait := because(ReasonStabilizing, "waiting until %s for the imbalance to persist", until.UTC().Format(time.RFC3339))
	wait.RequeueAfter = until.Sub(s.Now)
	return wait
}

// skew is the difference between the most and the least loaded node.
func skew(counts []NodeCount) int {
	if len(counts) == 0 {
		return 0
	}
	byLoad := func(a, b NodeCount) int { return cmp.Compare(a.Replicas, b.Replicas) }
	return slices.MaxFunc(counts, byLoad).Replicas - slices.MinFunc(counts, byLoad).Replicas
}

func because(reason Reason, format string, args ...any) Result {
	return Result{Reason: reason, Message: fmt.Sprintf(format, args...)}
}

// placement returns on which nodes each active volume has a running replica, and
// the number of such replicas per node, sorted by node name.
func placement(nodes []longhorn.Node, replicas []longhorn.Replica, active map[string]bool) (map[string]map[string]bool, []NodeCount) {
	placed := map[string]map[string]bool{}
	count := map[string]int{}
	for _, n := range nodes {
		count[n.Name] = 0
	}
	for _, r := range replicas {
		v, node := r.Spec.VolumeName, r.Spec.NodeID
		if !active[v] || node == "" || r.Status.CurrentState != longhorn.InstanceStateRunning {
			continue
		}
		if placed[v] == nil {
			placed[v] = map[string]bool{}
		}
		placed[v][node] = true
		count[node]++
	}

	counts := make([]NodeCount, 0, len(count))
	for node, n := range count {
		counts = append(counts, NodeCount{Node: node, Replicas: n})
	}
	slices.SortFunc(counts, func(a, b NodeCount) int { return cmp.Compare(a.Node, b.Node) })
	return placed, counts
}

// blocker returns why nothing may be moved right now. Its Reason is empty if
// the cluster is in a state that allows a move.
func blocker(s State, volumes []longhorn.Volume, active map[string]bool) Result {
	// A move in progress comes first: the volume is expected to be degraded then.
	for _, v := range volumes {
		if from, ok := v.Annotations[AnnotationMoveFrom]; ok {
			return nextStep(s, v, from)
		}
	}

	if len(s.Nodes) == 0 {
		// Most likely the wrong namespace; do not report this as balanced.
		return because(ReasonNodeNotReady, "no Longhorn nodes found")
	}
	stableSince, problem := nodesStableSince(s.KubeNodes, s.Nodes)
	if problem != "" {
		return because(ReasonNodeNotReady, "%s", problem)
	}
	if until := stableSince.Add(s.StabilizationWindow); s.Now.Before(until) {
		res := because(ReasonStabilizing, "waiting until %s for all nodes to stay ready", until.UTC().Format(time.RFC3339))
		res.RequeueAfter = until.Sub(s.Now)
		return res
	}
	if v := rebuildingVolume(active, s.Replicas, s.Engines); v != "" {
		return because(ReasonRebuildInProgress, "volume %s is rebuilding a replica", v)
	}
	for _, v := range volumes {
		if !active[v.Name] {
			continue
		}
		if v.Status.State != longhorn.VolumeStateAttached || v.Status.Robustness != longhorn.VolumeRobustnessHealthy {
			return because(ReasonVolumeNotHealthy, "volume %s is %s and %s", v.Name, v.Status.State, v.Status.Robustness)
		}
	}
	return Result{}
}

// nextMove picks a volume to move from a most loaded to a least loaded node.
// Only the target needs a schedulable disk: a full node is one to move replicas
// away from.
func nextMove(s State, volumes []longhorn.Volume, active map[string]bool, placed map[string]map[string]bool, counts []NodeCount) Result {
	byLoad := slices.Clone(counts)
	slices.SortStableFunc(byLoad, func(a, b NodeCount) int { return cmp.Compare(a.Replicas, b.Replicas) })
	lowest, highest := byLoad[0].Replicas, byLoad[len(byLoad)-1].Replicas
	if highest-lowest <= s.MaxSkew {
		return because(ReasonBalanced, "skew %d is within maxSkew %d", highest-lowest, s.MaxSkew)
	}

	targets := map[string]bool{}
	for _, n := range s.Nodes {
		if hasSchedulableDisk(n) {
			targets[n.Name] = true
		}
	}
	if !slices.ContainsFunc(byLoad, func(n NodeCount) bool { return n.Replicas == lowest && targets[n.Node] }) {
		return because(ReasonTargetDiskNotSchedulable, "skew is %d, but no least loaded node has a schedulable disk", highest-lowest)
	}

	// Every most and least loaded pair is as good as any other, so the volume
	// decides: the first one whose move failed longest ago, if ever.
	var best *Move
	for _, from := range byLoad {
		if from.Replicas != highest {
			continue
		}
		for _, to := range byLoad {
			if to.Replicas != lowest || !targets[to.Node] {
				continue
			}
			for _, v := range volumes {
				if active[v.Name] && movable(v) &&
					placed[v.Name][from.Node] && !placed[v.Name][to.Node] &&
					(best == nil || s.Aborted[v.Name].Before(s.Aborted[best.Volume])) {
					best = &Move{Volume: v.Name, From: from.Node, To: to.Node}
				}
			}
		}
	}
	if best != nil {
		res := because(ReasonMovePlanned, "move a replica of volume %s from %s to %s", best.Volume, best.From, best.To)
		res.Move = best
		return res
	}
	return because(ReasonNoCandidate, "skew is %d, but no volume can be moved", highest-lowest)
}

// movable reports whether the operator can move a replica of the volume. With
// data locality or auto-balance, Longhorn moves or deletes replicas on its own.
// With replica soft anti-affinity it may build the third replica next to
// another, and during an engine upgrade the replicas have to stay as they are.
// Where a volume leaves a setting to Longhorn's global one, that is not checked.
func movable(v longhorn.Volume) bool {
	switch v.Spec.ReplicaAutoBalance {
	case "", longhorn.ReplicaAutoBalanceIgnored, longhorn.ReplicaAutoBalanceDisabled:
	default:
		return false
	}
	return v.Spec.NumberOfReplicas == replicasPerVolume && v.Spec.MigrationNodeID == "" &&
		(v.Spec.DataLocality == "" || v.Spec.DataLocality == longhorn.DataLocalityDisabled) &&
		v.Spec.ReplicaSoftAntiAffinity != longhorn.ReplicaSoftAntiAffinityEnabled &&
		v.Spec.Image == v.Status.CurrentImage
}

// nodesStableSince returns the time since which all nodes have been ready and
// schedulable, or a description of the first node that is not.
//
// Kubernetes keeps no timestamp for uncordoning. Longhorn's Schedulable
// condition covers that as long as disable-scheduling-on-cordoned-node is true.
func nodesStableSince(kubeNodes []corev1.Node, nodes []longhorn.Node) (time.Time, string) {
	var since time.Time
	later := func(t time.Time) {
		if t.After(since) {
			since = t
		}
	}

	for _, n := range kubeNodes {
		if n.Spec.Unschedulable {
			return since, fmt.Sprintf("node %s is cordoned", n.Name)
		}
		i := slices.IndexFunc(n.Status.Conditions, func(c corev1.NodeCondition) bool { return c.Type == corev1.NodeReady })
		if i < 0 || n.Status.Conditions[i].Status != corev1.ConditionTrue {
			return since, fmt.Sprintf("node %s is not ready", n.Name)
		}
		later(n.Status.Conditions[i].LastTransitionTime.Time)
	}

	for _, n := range nodes {
		if !n.Spec.AllowScheduling || n.Spec.EvictionRequested {
			return since, fmt.Sprintf("scheduling is disabled on Longhorn node %s", n.Name)
		}
		for _, t := range []string{longhorn.NodeConditionTypeReady, longhorn.NodeConditionTypeSchedulable} {
			at, ok := trueSince(n.Status.Conditions, t)
			if !ok {
				return since, fmt.Sprintf("Longhorn node %s: condition %s is not True", n.Name, t)
			}
			later(at)
		}
	}
	return since, ""
}

// hasSchedulableDisk reports whether Longhorn can place a new replica on the node.
func hasSchedulableDisk(n longhorn.Node) bool {
	for name, disk := range n.Spec.Disks {
		status := n.Status.DiskStatus[name]
		if !disk.AllowScheduling || disk.EvictionRequested || status == nil {
			continue
		}
		_, ready := trueSince(status.Conditions, longhorn.DiskConditionTypeReady)
		_, schedulable := trueSince(status.Conditions, longhorn.DiskConditionTypeSchedulable)
		if ready && schedulable {
			return true
		}
	}
	return false
}

// trueSince returns when the condition became True.
func trueSince(conditions []longhorn.Condition, conditionType string) (time.Time, bool) {
	for _, c := range conditions {
		if c.Type == conditionType && c.Status == longhorn.ConditionStatusTrue {
			at, err := time.Parse(time.RFC3339, c.LastTransitionTime)
			return at, err == nil
		}
	}
	return time.Time{}, false
}

// rebuildingVolume returns the first active volume, by name, with a replica
// that is being rebuilt, or "".
func rebuildingVolume(active map[string]bool, replicas []longhorn.Replica, engines []longhorn.Engine) string {
	var found []string
	for _, r := range replicas {
		// Longhorn clears healthyAt before a rebuild.
		if r.Spec.HealthyAt == "" && r.Spec.FailedAt == "" {
			found = append(found, r.Spec.VolumeName)
		}
	}
	for _, e := range engines {
		for _, mode := range e.Status.ReplicaModeMap {
			if mode == longhorn.ReplicaModeWO {
				found = append(found, e.Spec.VolumeName)
			}
		}
		for _, status := range e.Status.RebuildStatus {
			if status != nil && status.IsRebuilding {
				found = append(found, e.Spec.VolumeName)
			}
		}
	}
	found = slices.DeleteFunc(found, func(v string) bool { return !active[v] })
	if len(found) == 0 {
		return ""
	}
	return slices.Min(found)
}
