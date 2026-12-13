package balance

import (
	"testing"
	"time"

	longhorn "github.com/longhorn/longhorn-manager/k8s/pkg/apis/longhorn/v1beta2"
)

// maintenance has one volume on node-1 and node-3 with a short stale timeout, and
// node-1 cordoned.
func maintenance() State {
	s := cluster([]string{n1, n3})
	s.Maintenance = &Maintenance{Wait: time.Hour, Max: 4 * time.Hour}
	s.Settings = append(s.Settings, setting(SettingReplenishmentWait, "420"))
	s.Volumes[0].Spec.StaleReplicaTimeout = 20
	s.KubeNodes[0].Spec.Unschedulable = true
	return s
}

// run writes what Maintain asks for until it asks for nothing more.
func run(t *testing.T, s *State) (last MaintenanceResult, writes int) {
	t.Helper()
	for range 10 {
		last = Maintain(*s)
		switch {
		case last.Setting != nil:
			s.Settings[len(s.Settings)-1] = *last.Setting
		case last.Volume != nil:
			s.Volumes[0] = *last.Volume
		default:
			return last, writes
		}
		writes++
	}
	t.Fatalf("does not settle: %+v", last)
	return last, writes
}

func values(s State) (string, int) {
	return s.Settings[len(s.Settings)-1].Value, s.Volumes[0].Spec.StaleReplicaTimeout
}

func expect(t *testing.T, s State, phase Phase, got MaintenanceResult, wait string, stale int) {
	t.Helper()
	if w, st := values(s); got.Phase != phase || w != wait || st != stale {
		t.Errorf("phase %s, wait %s, stale %d; want %s, %s, %d (%s)", got.Phase, w, st, phase, wait, stale, got.Message)
	}
}

func TestMaintenance(t *testing.T) {
	s := maintenance()
	first := Maintain(s)
	if !first.Started || first.Setting == nil || first.RequeueAfter != 4*time.Hour {
		t.Fatalf("got %+v", first)
	}
	got, writes := run(t, &s)
	expect(t, s, PhaseActive, got, "3600", 240)
	if writes != 2 {
		t.Errorf("%d writes", writes)
	}

	// A starting longhorn-manager sets the configured value again.
	s.Settings[len(s.Settings)-1].Value = "420"
	got, _ = run(t, &s)
	expect(t, s, PhaseActive, got, "3600", 240)

	// Back, but the replica is not rebuilt yet.
	s.KubeNodes[0].Spec.Unschedulable = false
	s.Volumes[0].Status.Robustness = longhorn.VolumeRobustnessDegraded
	got, _ = run(t, &s)
	expect(t, s, PhaseRecovering, got, "3600", 240)
	// That is when the returning node's longhorn-manager starts.
	s.Settings[len(s.Settings)-1].Value = "420"
	got, _ = run(t, &s)
	expect(t, s, PhaseRecovering, got, "3600", 240)

	s.Volumes[0].Status.Robustness = longhorn.VolumeRobustnessHealthy
	got, _ = run(t, &s)
	expect(t, s, PhaseInactive, got, "420", 20)
	if len(s.Settings[len(s.Settings)-1].Annotations) != 0 || len(s.Volumes[0].Annotations) != 0 {
		t.Errorf("marks left: %v %v", s.Settings[len(s.Settings)-1].Annotations, s.Volumes[0].Annotations)
	}
}

func TestMaintenanceExpires(t *testing.T) {
	s := maintenance()
	run(t, &s)
	s.Now = s.Now.Add(4 * time.Hour)
	got, _ := run(t, &s)
	// It does not start again while the node stays cordoned.
	expect(t, s, PhaseExpired, got, "420", 20)

	s.KubeNodes[0].Spec.Unschedulable = false
	got, _ = run(t, &s)
	expect(t, s, PhaseInactive, got, "420", 20)
	if len(s.Settings[len(s.Settings)-1].Annotations) != 0 {
		t.Errorf("marks left: %v", s.Settings[len(s.Settings)-1].Annotations)
	}
}

func TestMaintenanceSwitchedOffRestores(t *testing.T) {
	s := maintenance()
	run(t, &s)
	s.Maintenance = nil
	got, _ := run(t, &s)
	expect(t, s, PhaseInactive, got, "420", 20)
}

func TestMaintenanceLeavesValuesOfOthers(t *testing.T) {
	// Longer timeouts than asked for stay.
	s := maintenance()
	s.Settings[len(s.Settings)-1].Value = "7200"
	s.Volumes[0].Spec.StaleReplicaTimeout = 2880
	got, _ := run(t, &s)
	expect(t, s, PhaseActive, got, "7200", 2880)
	s.KubeNodes[0].Spec.Unschedulable = false
	got, _ = run(t, &s)
	expect(t, s, PhaseInactive, got, "7200", 2880)

	// A value changed during the maintenance is not overwritten at its end.
	s = maintenance()
	run(t, &s)
	s.Volumes[0].Spec.StaleReplicaTimeout = 500
	s.KubeNodes[0].Spec.Unschedulable = false
	got, _ = run(t, &s)
	expect(t, s, PhaseInactive, got, "420", 500)
}

func TestNoMaintenanceWithoutCordon(t *testing.T) {
	s := maintenance()
	s.KubeNodes[0].Spec.Unschedulable = false
	if got, writes := run(t, &s); writes != 0 || got.Phase != PhaseInactive {
		t.Errorf("%d writes, %+v", writes, got)
	}
}
