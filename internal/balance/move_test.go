package balance

import (
	"testing"
	"time"

	longhorn "github.com/longhorn/longhorn-manager/k8s/pkg/apis/longhorn/v1beta2"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// The volume vol-00 is moved from node-1 to node-2; node-3 keeps its replica.
const (
	moved  = "vol-00"
	source = moved + "-r-" + n1
	added  = moved + "-r-" + n2
)

// started is the state right after the move was started: three replicas wanted,
// no third one yet.
func started() State {
	s := cluster([]string{n1, n3})
	s.Volumes[0].Annotations = map[string]string{AnnotationMoveFrom: n1}
	s.Volumes[0].Spec.NumberOfReplicas = 3
	s.Volumes[0].Status.Robustness = longhorn.VolumeRobustnessDegraded
	return s
}

// addReplica adds the third replica, still being built.
func addReplica(s *State, node string) {
	r := longhorn.Replica{ObjectMeta: metav1.ObjectMeta{Name: added}}
	r.Spec.VolumeName = moved
	r.Spec.NodeID = node
	r.Status.CurrentState = longhorn.InstanceStateRunning
	s.Replicas = append(s.Replicas, r)
	s.Engines[0].Status.ReplicaModeMap[added] = longhorn.ReplicaModeWO
}

func rebuilt() State {
	s := started()
	addReplica(&s, n2)
	s.Replicas[2].Spec.HealthyAt = now.Format(time.RFC3339)
	s.Engines[0].Status.ReplicaModeMap[added] = longhorn.ReplicaModeRW
	s.Volumes[0].Status.Robustness = longhorn.VolumeRobustnessHealthy
	return s
}

func scaledDown() State {
	s := rebuilt()
	s.Volumes[0].Spec.NumberOfReplicas = 2
	return s
}

func removeReplica(s *State, i int) {
	delete(s.Engines[0].Status.ReplicaModeMap, s.Replicas[i].Name)
	s.Replicas = append(s.Replicas[:i], s.Replicas[i+1:]...)
}

// unschedulable is what Longhorn does if no node passes its check: it sets the
// condition and creates no replica.
func unschedulable(s *State) {
	s.Volumes[0].Status.Conditions = []longhorn.Condition{{
		Type: longhorn.VolumeConditionTypeScheduled, Status: longhorn.ConditionStatusFalse,
		Reason: longhorn.VolumeConditionReasonReplicaSchedulingFailure,
	}}
}

// running gives the move of a state a start time and a limit of one hour.
func running(state func() State, since time.Duration, change ...func(*State)) func() State {
	return func() State {
		s := state()
		s.MoveTimeout = time.Hour
		s.Volumes[0].Annotations[AnnotationMoveStarted] = now.Add(-since).Format(time.RFC3339)
		for _, c := range change {
			c(&s)
		}
		return s
	}
}

// Every snapshot is what a restarted operator finds, so this also covers a
// restart at any point of a move.
func TestMoveInProgress(t *testing.T) {
	with := func(state func() State, change func(*State)) func() State {
		return func() State {
			s := state()
			change(&s)
			return s
		}
	}
	nodeDown := func(s *State) {
		s.KubeNodes[1].Status.Conditions[0].Status = corev1.ConditionUnknown
		s.Nodes[1].Status.Conditions[0].Status = longhorn.ConditionStatusFalse
	}
	detached := func(s *State) {
		s.Volumes[0].Status.State = longhorn.VolumeStateDetached
		s.Volumes[0].Status.Robustness = longhorn.VolumeRobustnessUnknown
	}

	tests := []struct {
		name    string
		state   func() State
		want    Action // empty: wait
		replica string
	}{
		{name: "just started", state: started},
		{name: "rebuilding", state: with(started, func(s *State) { addReplica(s, n2) })},
		{name: "node fails during the rebuild", state: with(started, func(s *State) { addReplica(s, n2); nodeDown(s) })},
		{name: "node fails after the rebuild", state: with(rebuilt, nodeDown)},
		{name: "node fails before the delete", state: with(scaledDown, nodeDown)},
		{name: "auto-balance enabled after the rebuild", state: with(rebuilt, func(s *State) { s.Settings[0].Value = "best-effort" })},
		{name: "node cordoned", state: with(rebuilt, func(s *State) { s.KubeNodes[2].Spec.Unschedulable = true })},
		{name: "rebuilt", state: rebuilt, want: ActionScaleDown},
		{name: "rebuilt, engine not there yet", state: with(rebuilt, func(s *State) { s.Engines[0].Status.ReplicaModeMap[added] = longhorn.ReplicaModeWO })},
		{name: "detached after the rebuild", state: with(rebuilt, detached)},
		{name: "detached before the delete", state: with(scaledDown, detached)},
		{name: "no node for the new replica", state: with(started, unschedulable), want: ActionAbort},
		{
			name: "new replica created, but not placed",
			state: with(started, func(s *State) {
				unschedulable(s)
				addReplica(s, "")
				delete(s.Engines[0].Status.ReplicaModeMap, added)
			}),
			want: ActionAbort,
		},
		{
			name:  "scheduling failure reported while a replica is being built",
			state: with(started, func(s *State) { unschedulable(s); addReplica(s, n2) }),
		},
		{name: "scaled down", state: scaledDown, want: ActionDeleteReplica, replica: source},
		{
			name:  "scaled down, another replica being evicted",
			state: with(scaledDown, func(s *State) { s.Replicas[1].Spec.EvictionRequested = true }),
		},
		{
			name:  "scaled down, but degraded",
			state: with(scaledDown, func(s *State) { s.Volumes[0].Status.Robustness = longhorn.VolumeRobustnessDegraded }),
		},
		{
			name:  "scaled down, another replica not healthy",
			state: with(scaledDown, func(s *State) { s.Engines[0].Status.ReplicaModeMap[moved+"-r-"+n3] = longhorn.ReplicaModeERR }),
		},
		{
			name: "source replica being deleted",
			state: with(scaledDown, func(s *State) {
				s.Replicas[0].DeletionTimestamp = &metav1.Time{Time: now}
			}),
		},
		{name: "source replica gone", state: with(scaledDown, func(s *State) { removeReplica(s, 0) }), want: ActionFinish},
		{name: "not yet timed out", state: running(started, 59*time.Minute, func(s *State) { addReplica(s, n2) })},
		{name: "timed out", state: running(started, time.Hour, func(s *State) { addReplica(s, n2) }), want: ActionScaleDown},
		{name: "timed out without a new replica", state: running(started, time.Hour), want: ActionScaleDown},
		{name: "timed out, but healthy", state: running(rebuilt, 2*time.Hour), want: ActionScaleDown},
		{
			name: "timed out, an old replica not healthy",
			state: running(started, time.Hour, func(s *State) {
				addReplica(s, n2)
				s.Engines[0].Status.ReplicaModeMap[moved+"-r-"+n3] = longhorn.ReplicaModeERR
			}),
		},
		{
			name: "timed out and scaled down",
			state: running(started, time.Hour, func(s *State) {
				addReplica(s, n2)
				s.Volumes[0].Spec.NumberOfReplicas = 2
				s.Volumes[0].Status.Robustness = longhorn.VolumeRobustnessHealthy
			}),
			want: ActionDeleteReplica, replica: added,
		},
		{name: "timed out, unfinished replica gone", state: running(started, time.Hour, func(s *State) {
			s.Volumes[0].Spec.NumberOfReplicas = 2
			s.Volumes[0].Status.Robustness = longhorn.VolumeRobustnessHealthy
		}), want: ActionAbort},
		{name: "rebuilt after the timeout", state: running(scaledDown, 2*time.Hour), want: ActionDeleteReplica, replica: source},
		{name: "new replica lost", state: with(scaledDown, func(s *State) { removeReplica(s, 2) }), want: ActionAbort},
		{
			name: "replica count changed by somebody else",
			state: with(rebuilt, func(s *State) {
				s.Volumes[0].Spec.NumberOfReplicas = 4
			}),
			want: ActionAbort,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := Plan(tt.state())
			if got.Reason != ReasonMoveInProgress || got.Move != nil || got.Moving != moved {
				t.Fatalf("got %s (%s)", got.Reason, got.Message)
			}
			switch {
			case tt.want == "" && got.Step != nil:
				t.Errorf("unexpected step %+v (%s)", *got.Step, got.Message)
			case tt.want != "":
				want := Step{Action: tt.want, Volume: moved, From: n1, Replica: tt.replica}
				if got.Step == nil || *got.Step != want {
					t.Errorf("step = %+v, want %+v (%s)", got.Step, want, got.Message)
				}
			}
		})
	}
}
