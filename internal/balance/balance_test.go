package balance

import (
	"fmt"
	"slices"
	"testing"
	"time"

	longhorn "github.com/longhorn/longhorn-manager/k8s/pkg/apis/longhorn/v1beta2"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

var now = time.Date(2030, 1, 1, 12, 0, 0, 0, time.UTC)

const (
	n1 = "node-1"
	n2 = "node-2"
	n3 = "node-3"

	secondVolume = "vol-01"
)

// cluster returns three nodes that have been ready for a day and one attached,
// healthy volume per entry of placement, with replicas on the given nodes.
func cluster(placement ...[]string) State {
	since := now.Add(-24 * time.Hour)
	s := State{Now: now, StabilizationWindow: 30 * time.Minute, MaxSkew: 1, UnbalancedSince: since}
	for _, name := range []string{n1, n2, n3} {
		s.KubeNodes = append(s.KubeNodes, kubeNode(name, since))
		s.Nodes = append(s.Nodes, longhornNode(name, since))
	}
	s.Settings = []longhorn.Setting{
		setting("replica-auto-balance", "disabled"), setting("replica-soft-anti-affinity", "false"),
	}
	for i, nodes := range placement {
		s.addVolume(fmt.Sprintf("vol-%02d", i), nodes...)
	}
	return s
}

func setting(name, value string) longhorn.Setting {
	return longhorn.Setting{ObjectMeta: metav1.ObjectMeta{Name: name}, Value: value}
}

func kubeNode(name string, since time.Time) corev1.Node {
	return corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Status: corev1.NodeStatus{Conditions: []corev1.NodeCondition{{
			Type: corev1.NodeReady, Status: corev1.ConditionTrue, LastTransitionTime: metav1.NewTime(since),
		}}},
	}
}

func conditions(since time.Time, types ...string) []longhorn.Condition {
	out := make([]longhorn.Condition, 0, len(types))
	for _, t := range types {
		out = append(out, longhorn.Condition{Type: t, Status: longhorn.ConditionStatusTrue, LastTransitionTime: since.Format(time.RFC3339)})
	}
	return out
}

func longhornNode(name string, since time.Time) longhorn.Node {
	return longhorn.Node{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: longhorn.NodeSpec{
			AllowScheduling: true,
			Disks:           map[string]longhorn.DiskSpec{"disk": {AllowScheduling: true}},
		},
		Status: longhorn.NodeStatus{
			Conditions: conditions(since, longhorn.NodeConditionTypeReady, longhorn.NodeConditionTypeSchedulable),
			DiskStatus: map[string]*longhorn.DiskStatus{"disk": {
				Conditions: conditions(since, longhorn.DiskConditionTypeReady, longhorn.DiskConditionTypeSchedulable),
			}},
		},
	}
}

func (s *State) addVolume(name string, nodes ...string) {
	s.Volumes = append(s.Volumes, longhorn.Volume{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec:       longhorn.VolumeSpec{NumberOfReplicas: len(nodes)},
		Status:     longhorn.VolumeStatus{State: longhorn.VolumeStateAttached, Robustness: longhorn.VolumeRobustnessHealthy},
	})
	engine := longhorn.Engine{ObjectMeta: metav1.ObjectMeta{Name: name + "-e"}}
	engine.Spec.VolumeName = name
	engine.Status.ReplicaModeMap = map[string]longhorn.ReplicaMode{}
	for _, node := range nodes {
		r := longhorn.Replica{ObjectMeta: metav1.ObjectMeta{Name: name + "-r-" + node}}
		r.Spec.VolumeName = name
		r.Spec.NodeID = node
		r.Spec.HealthyAt = now.Add(-time.Hour).Format(time.RFC3339)
		r.Status.CurrentState = longhorn.InstanceStateRunning
		s.Replicas = append(s.Replicas, r)
		engine.Status.ReplicaModeMap[r.Name] = longhorn.ReplicaModeRW
	}
	s.Engines = append(s.Engines, engine)
}

// oneNodeEmpty has 11 volumes on node-1 and node-3 and nothing on node-2.
func oneNodeEmpty() State {
	return cluster(slices.Repeat([][]string{{n1, n3}}, 11)...)
}

func counts(r Result) []int {
	out := make([]int, 0, len(r.Counts))
	for _, c := range r.Counts {
		out = append(out, c.Replicas)
	}
	return out
}

// apply performs a move the way it ends up in the cluster.
func apply(s *State, m Move) {
	for i := range s.Replicas {
		if r := &s.Replicas[i]; r.Spec.VolumeName == m.Volume && r.Spec.NodeID == m.From {
			r.Spec.NodeID = m.To
		}
	}
}

func TestOneNodeEmptyEndsUpBalanced(t *testing.T) {
	s := oneNodeEmpty()
	moves := 0
	for {
		r := Plan(s)
		if r.Move == nil {
			if r.Reason != ReasonBalanced {
				t.Fatalf("reason = %s: %s", r.Reason, r.Message)
			}
			if got, want := counts(r), []int{7, 7, 8}; !slices.Equal(got, want) {
				t.Fatalf("counts = %v, want %v", got, want)
			}
			break
		}
		if r.Move.To != n2 {
			t.Fatalf("move to %s, want %s", r.Move.To, n2)
		}
		apply(&s, *r.Move)
		if moves++; moves > 22 {
			t.Fatal("does not converge")
		}
	}
	if moves != 7 {
		t.Errorf("moves = %d, want 7", moves)
	}
}

func TestPlan(t *testing.T) {
	balanced := func() State {
		return cluster([]string{n1, n2}, []string{n2, n3}, []string{n1, n3})
	}
	// degraded and rebuilding state of the first volume of oneNodeEmpty
	degrade := func(s *State) { s.Volumes[0].Status.Robustness = longhorn.VolumeRobustnessDegraded }

	tests := []struct {
		name  string
		state func() State
		want  Reason
		move  *Move
	}{
		{
			name:  "one node empty",
			state: oneNodeEmpty,
			want:  ReasonMovePlanned,
			move:  &Move{Volume: "vol-00", From: n1, To: n2},
		},
		{name: "already balanced", state: balanced, want: ReasonBalanced},
		{
			name: "skew within maxSkew",
			state: func() State {
				s := cluster([]string{n1, n2}, []string{n1, n3}, []string{n1, n3})
				s.MaxSkew = 2
				return s
			},
			want: ReasonBalanced,
		},
		{
			name: "volume degraded",
			state: func() State {
				s := oneNodeEmpty()
				degrade(&s)
				return s
			},
			want: ReasonVolumeNotHealthy,
		},
		{
			name: "volume attaching",
			state: func() State {
				s := oneNodeEmpty()
				s.Volumes[0].Status.State = longhorn.VolumeStateAttaching
				return s
			},
			want: ReasonVolumeNotHealthy,
		},
		{
			name: "replica mode WO",
			state: func() State {
				s := oneNodeEmpty()
				s.Engines[0].Status.ReplicaModeMap["vol-00-r-"+n1] = longhorn.ReplicaModeWO
				return s
			},
			want: ReasonRebuildInProgress,
		},
		{
			name: "engine reports a rebuild",
			state: func() State {
				s := oneNodeEmpty()
				s.Engines[0].Status.RebuildStatus = map[string]*longhorn.RebuildStatus{"x": {IsRebuilding: true}}
				return s
			},
			want: ReasonRebuildInProgress,
		},
		{
			name: "replica not healthy yet",
			state: func() State {
				s := oneNodeEmpty()
				s.Replicas[0].Spec.HealthyAt = ""
				return s
			},
			want: ReasonRebuildInProgress,
		},
		{
			name: "node fails during a rebuild",
			state: func() State {
				s := oneNodeEmpty()
				degrade(&s)
				s.Engines[0].Status.ReplicaModeMap["vol-00-r-"+n1] = longhorn.ReplicaModeWO
				s.KubeNodes[2].Status.Conditions[0].Status = corev1.ConditionUnknown
				s.Nodes[2].Status.Conditions[0].Status = longhorn.ConditionStatusFalse
				return s
			},
			want: ReasonNodeNotReady,
		},
		{
			name: "no Longhorn nodes, e.g. wrong namespace",
			state: func() State {
				s := oneNodeEmpty()
				s.Nodes = nil
				return s
			},
			want: ReasonNodeNotReady,
		},
		{
			name: "node cordoned",
			state: func() State {
				s := oneNodeEmpty()
				s.KubeNodes[1].Spec.Unschedulable = true
				return s
			},
			want: ReasonNodeNotReady,
		},
		{
			name: "Longhorn node not schedulable",
			state: func() State {
				s := oneNodeEmpty()
				s.Nodes[1].Status.Conditions[1].Status = longhorn.ConditionStatusFalse
				return s
			},
			want: ReasonNodeNotReady,
		},
		{
			name: "scheduling disabled on Longhorn node",
			state: func() State {
				s := oneNodeEmpty()
				s.Nodes[1].Spec.AllowScheduling = false
				return s
			},
			want: ReasonNodeNotReady,
		},
		{
			name: "disk of the target node full",
			state: func() State {
				s := oneNodeEmpty()
				s.Nodes[1].Status.DiskStatus["disk"].Conditions[1].Status = longhorn.ConditionStatusFalse
				return s
			},
			want: ReasonTargetDiskNotSchedulable,
		},
		{
			name: "disk of the source node full",
			state: func() State {
				s := oneNodeEmpty()
				s.Nodes[0].Status.DiskStatus["disk"].Conditions[1].Status = longhorn.ConditionStatusFalse
				return s
			},
			want: ReasonMovePlanned,
			move: &Move{Volume: "vol-00", From: n1, To: n2},
		},
		{
			name: "operator restarted during a move",
			state: func() State {
				s := oneNodeEmpty()
				s.Volumes[0].Annotations = map[string]string{AnnotationMoveFrom: n1}
				s.Volumes[0].Spec.NumberOfReplicas = 3
				degrade(&s)
				return s
			},
			want: ReasonMoveInProgress,
		},
		{
			name: "somebody else's volume with 3 replicas is not picked",
			state: func() State {
				s := oneNodeEmpty()
				s.Volumes[0].Spec.NumberOfReplicas = 3
				return s
			},
			want: ReasonMovePlanned,
			move: &Move{Volume: secondVolume, From: n1, To: n2},
		},
		{
			name: "no volume can be moved",
			state: func() State {
				return cluster([]string{n1}, []string{n1})
			},
			want: ReasonNoCandidate,
		},
		{
			name: "detached volume and its stopped replicas are ignored",
			state: func() State {
				s := balanced()
				s.addVolume("vol-detached", n1, n3)
				s.Volumes[3].Status = longhorn.VolumeStatus{State: longhorn.VolumeStateDetached, Robustness: longhorn.VolumeRobustnessUnknown}
				for i := 6; i < 8; i++ {
					s.Replicas[i].Status.CurrentState = longhorn.InstanceStateStopped
					s.Replicas[i].Spec.HealthyAt = ""
				}
				return s
			},
			want: ReasonBalanced,
		},
		{
			name: "detached volume is never moved",
			state: func() State {
				s := oneNodeEmpty()
				s.Volumes[0].Status = longhorn.VolumeStatus{State: longhorn.VolumeStateDetached, Robustness: longhorn.VolumeRobustnessUnknown}
				return s
			},
			want: ReasonMovePlanned,
			move: &Move{Volume: secondVolume, From: n1, To: n2},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := Plan(tt.state())
			if got.Reason != tt.want {
				t.Fatalf("reason = %s (%s), want %s", got.Reason, got.Message, tt.want)
			}
			switch {
			case tt.move == nil && got.Move != nil:
				t.Errorf("unexpected move %+v", *got.Move)
			case tt.move != nil && (got.Move == nil || *got.Move != *tt.move):
				t.Errorf("move = %+v, want %+v", got.Move, *tt.move)
			}
		})
	}
}

func TestImbalanceHasToPersist(t *testing.T) {
	for name, since := range map[string]time.Time{"just seen": {}, "ten minutes ago": now.Add(-10 * time.Minute)} {
		t.Run(name, func(t *testing.T) {
			s := oneNodeEmpty()
			s.UnbalancedSince = since
			got := Plan(s)
			if got.Reason != ReasonStabilizing || got.Move != nil || !got.Unbalanced {
				t.Fatalf("got %+v", got)
			}
			s.Now = s.Now.Add(got.RequeueAfter)
			if s.UnbalancedSince.IsZero() {
				s.UnbalancedSince = now
			}
			if got := Plan(s); got.Reason != ReasonMovePlanned {
				t.Errorf("after the window: %s (%s)", got.Reason, got.Message)
			}
		})
	}
}

func TestVolumesThatAreNotMoved(t *testing.T) {
	for name, change := range map[string]func(*longhorn.Volume){
		"data locality": func(v *longhorn.Volume) { v.Spec.DataLocality = longhorn.DataLocalityBestEffort },
		"migrating":     func(v *longhorn.Volume) { v.Spec.MigrationNodeID = n2 },
		"auto-balance":  func(v *longhorn.Volume) { v.Spec.ReplicaAutoBalance = longhorn.ReplicaAutoBalanceLeastEffort },
		"soft anti-affinity": func(v *longhorn.Volume) {
			v.Spec.ReplicaSoftAntiAffinity = longhorn.ReplicaSoftAntiAffinityEnabled
		},
		"engine upgrade": func(v *longhorn.Volume) { v.Spec.Image = "new-engine" },
	} {
		t.Run(name, func(t *testing.T) {
			s := oneNodeEmpty()
			change(&s.Volumes[0])
			if got := Plan(s); got.Move == nil || got.Move.Volume != secondVolume {
				t.Errorf("got %+v", got)
			}
		})
	}
}

func TestAbortedVolumesAreTriedLast(t *testing.T) {
	s := oneNodeEmpty()
	first := s.Volumes[0].Name
	s.Aborted = map[string]time.Time{first: now}
	if got := Plan(s); got.Move == nil || got.Move.Volume != secondVolume {
		t.Errorf("got %+v", got)
	}

	// All of them failed: the longest ago comes first.
	for _, v := range s.Volumes {
		s.Aborted[v.Name] = now
	}
	s.Aborted[secondVolume] = now.Add(-time.Hour)
	if got := Plan(s); got.Move == nil || got.Move.Volume != secondVolume {
		t.Errorf("got %+v", got)
	}
}

func TestUnsafeLonghornSettings(t *testing.T) {
	for name, change := range map[string]func(*State){
		"auto-balance":       func(s *State) { s.Settings[0].Value = "least-effort" },
		"soft anti-affinity": func(s *State) { s.Settings[1].Value = "true" },
		"setting missing":    func(s *State) { s.Settings = s.Settings[:1] },
	} {
		t.Run(name, func(t *testing.T) {
			s := oneNodeEmpty()
			change(&s)
			if got := Plan(s); got.Move != nil || got.Reason != ReasonUnsafeLonghornSetting || !got.Unbalanced {
				t.Errorf("got %+v", got)
			}
		})
	}
}

func TestStabilizationWindow(t *testing.T) {
	recent := now.Add(-10 * time.Minute)
	for name, change := range map[string]func(*State){
		"Kubernetes node ready": func(s *State) { s.KubeNodes[1] = kubeNode(n2, recent) },
		"Longhorn node":         func(s *State) { s.Nodes[1] = longhornNode(n2, recent) },
	} {
		t.Run(name, func(t *testing.T) {
			s := oneNodeEmpty()
			change(&s)
			got := Plan(s)
			if got.Reason != ReasonStabilizing || got.RequeueAfter != 20*time.Minute {
				t.Fatalf("got %s, requeue %s; want %s, requeue 20m", got.Reason, got.RequeueAfter, ReasonStabilizing)
			}
			s.Now = s.Now.Add(got.RequeueAfter)
			if got := Plan(s); got.Reason != ReasonMovePlanned {
				t.Errorf("after the window: %s (%s)", got.Reason, got.Message)
			}
		})
	}
}
