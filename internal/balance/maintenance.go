package balance

import (
	"cmp"
	"fmt"
	"slices"
	"strconv"
	"time"

	longhorn "github.com/longhorn/longhorn-manager/k8s/pkg/apis/longhorn/v1beta2"
	corev1 "k8s.io/api/core/v1"
)

// SettingReplenishmentWait is how long Longhorn waits for a lost replica to
// come back before it builds a new one, in seconds.
const SettingReplenishmentWait = "replica-replenishment-wait-interval"

// What was changed for a maintenance is noted on the objects themselves, so
// that it can be undone after a restart of the operator.
const (
	AnnotationOriginal = "shepherd.steled.github.io/maintenance-original"
	AnnotationRaised   = "shepherd.steled.github.io/maintenance-raised"
	// AnnotationSince is only on the setting.
	AnnotationSince = "shepherd.steled.github.io/maintenance-since"
)

// Maintenance configures what happens while a node is cordoned.
type Maintenance struct {
	// Wait is the replenishment wait interval during a maintenance.
	Wait time.Duration
	// Max is how long after its start the old values come back anyway.
	Max time.Duration
}

// Phase says where a maintenance stands.
type Phase string

const (
	PhaseInactive   Phase = "Inactive"
	PhaseActive     Phase = "Active"
	PhaseRecovering Phase = "Recovering"
	PhaseExpired    Phase = "Expired"
)

// MaintenanceResult is the outcome of Maintain.
type MaintenanceResult struct {
	Phase   Phase
	Message string
	// Setting or Volume is the changed copy of an object to be written; at most
	// one of them is set.
	Setting *longhorn.Setting
	Volume  *longhorn.Volume
	// Started and Ended mark the writes that begin and finish a maintenance.
	Started, Ended bool
	// RequeueAfter is set if time alone will change the result.
	RequeueAfter time.Duration
}

// Maintain returns the next write that lets Longhorn wait longer while a node is
// cordoned, or that undoes this afterwards.
//
// Two of Longhorn's timeouts matter. The setting delays the new replica. A
// volume's staleReplicaTimeout removes the lost one, and without it Longhorn
// builds a new one at once, so it is raised too.
func Maintain(s State) MaintenanceResult {
	i := slices.IndexFunc(s.Settings, func(c longhorn.Setting) bool { return c.Name == SettingReplenishmentWait })
	if i < 0 {
		return MaintenanceResult{Phase: PhaseInactive, Message: "Longhorn setting " + SettingReplenishmentWait + " not found"}
	}
	setting := s.Settings[i].DeepCopy()
	volumes := slices.Clone(s.Volumes)
	slices.SortFunc(volumes, func(a, b longhorn.Volume) int { return cmp.Compare(a.Name, b.Name) })

	cordoned := map[string]bool{}
	for _, n := range s.KubeNodes {
		if n.Spec.Unschedulable {
			cordoned[n.Name] = true
		}
	}
	since, err := time.Parse(time.RFC3339, setting.Annotations[AnnotationSince])
	running := err == nil

	switch {
	case s.Maintenance == nil || (len(cordoned) == 0 && !running):
		return end(setting, volumes, running, "no node is cordoned")
	case running && !s.Now.Before(since.Add(s.Maintenance.Max)):
		return expire(setting, volumes, len(cordoned) == 0, s.Maintenance.Max)
	}

	res := MaintenanceResult{Phase: PhaseActive, Message: "a node is cordoned, Longhorn waits longer for its replicas"}
	if len(cordoned) == 0 {
		problem := unrecovered(s)
		if problem == "" {
			return end(setting, volumes, running, "all nodes are back")
		}
		// The values stay raised, also against a starting longhorn-manager.
		res.Phase, res.Message = PhaseRecovering, "waiting to restore Longhorn's values, "+problem
	}
	if !running {
		since = s.Now
		res.Started = true
	}
	res.RequeueAfter = since.Add(s.Maintenance.Max).Sub(s.Now)

	current, err := strconv.Atoi(setting.Value)
	if err != nil {
		return MaintenanceResult{Phase: PhaseInactive, Message: fmt.Sprintf("Longhorn setting %s is %q, not a number", setting.Name, setting.Value)}
	}
	want := strconv.Itoa(max(current, int(s.Maintenance.Wait.Seconds())))
	// Longhorn sets the configured value again whenever a manager starts.
	if res.Started || setting.Value != want {
		if setting.Annotations == nil {
			setting.Annotations = map[string]string{}
		}
		if res.Started || setting.Value != setting.Annotations[AnnotationRaised] {
			setting.Annotations[AnnotationOriginal] = setting.Value
		}
		setting.Annotations[AnnotationRaised] = want
		setting.Annotations[AnnotationSince] = since.UTC().Format(time.RFC3339)
		setting.Value = want
		res.Setting = setting
		return res
	}

	minutes := int(s.Maintenance.Max.Minutes())
	for _, v := range volumes {
		if _, done := v.Annotations[AnnotationOriginal]; done {
			continue
		}
		// 0 means never.
		if v.Spec.StaleReplicaTimeout <= 0 || v.Spec.StaleReplicaTimeout >= minutes || !hasReplicaOn(s.Replicas, v.Name, cordoned) {
			continue
		}
		changed := v.DeepCopy()
		if changed.Annotations == nil {
			changed.Annotations = map[string]string{}
		}
		changed.Annotations[AnnotationOriginal] = strconv.Itoa(v.Spec.StaleReplicaTimeout)
		changed.Annotations[AnnotationRaised] = strconv.Itoa(minutes)
		changed.Spec.StaleReplicaTimeout = minutes
		res.Volume = changed
		return res
	}
	return res
}

// end restores the volumes and then the setting, and forgets the maintenance.
func end(setting *longhorn.Setting, volumes []longhorn.Volume, running bool, why string) MaintenanceResult {
	res := MaintenanceResult{Phase: PhaseInactive, Message: why}
	if res.Volume = restoreVolume(volumes); res.Volume == nil && running {
		restoreValue(setting)
		delete(setting.Annotations, AnnotationOriginal)
		delete(setting.Annotations, AnnotationRaised)
		delete(setting.Annotations, AnnotationSince)
		res.Setting, res.Ended = setting, true
	}
	return res
}

// expire restores the values but remembers the maintenance while a node is still
// cordoned, so that it does not start again.
func expire(setting *longhorn.Setting, volumes []longhorn.Volume, uncordoned bool, limit time.Duration) MaintenanceResult {
	message := fmt.Sprintf("the maintenance took longer than %s, Longhorn's values are restored", limit)
	if restoreValue(setting) {
		return MaintenanceResult{Phase: PhaseExpired, Message: message, Setting: setting}
	}
	if v := restoreVolume(volumes); v != nil {
		return MaintenanceResult{Phase: PhaseExpired, Message: message, Volume: v}
	}
	if uncordoned {
		return end(setting, volumes, true, "no node is cordoned")
	}
	return MaintenanceResult{Phase: PhaseExpired, Message: message}
}

// restoreValue puts the original value back, unless somebody else has changed it.
func restoreValue(setting *longhorn.Setting) bool {
	original := setting.Annotations[AnnotationOriginal]
	if setting.Value != setting.Annotations[AnnotationRaised] || setting.Value == original {
		return false
	}
	setting.Value = original
	return true
}

// restoreVolume returns the first volume with a raised timeout, restored.
func restoreVolume(volumes []longhorn.Volume) *longhorn.Volume {
	for _, v := range volumes {
		original, ok := v.Annotations[AnnotationOriginal]
		if !ok {
			continue
		}
		changed := v.DeepCopy()
		if minutes, err := strconv.Atoi(original); err == nil && strconv.Itoa(v.Spec.StaleReplicaTimeout) == v.Annotations[AnnotationRaised] {
			changed.Spec.StaleReplicaTimeout = minutes
		}
		delete(changed.Annotations, AnnotationOriginal)
		delete(changed.Annotations, AnnotationRaised)
		return changed
	}
	return nil
}

func hasReplicaOn(replicas []longhorn.Replica, volume string, nodes map[string]bool) bool {
	return slices.ContainsFunc(replicas, func(r longhorn.Replica) bool {
		return r.Spec.VolumeName == volume && nodes[r.Spec.NodeID]
	})
}

// unrecovered says what is still missing after the last node was uncordoned.
// Restoring the values earlier could make Longhorn replace a replica that is
// about to be reused.
func unrecovered(s State) string {
	for _, n := range s.KubeNodes {
		if !slices.ContainsFunc(n.Status.Conditions, func(c corev1.NodeCondition) bool {
			return c.Type == corev1.NodeReady && c.Status == corev1.ConditionTrue
		}) {
			return fmt.Sprintf("node %s is not ready", n.Name)
		}
	}
	for _, n := range s.Nodes {
		for _, t := range []string{longhorn.NodeConditionTypeReady, longhorn.NodeConditionTypeSchedulable} {
			if _, ok := trueSince(n.Status.Conditions, t); !ok {
				return fmt.Sprintf("Longhorn node %s: condition %s is not True", n.Name, t)
			}
		}
	}
	for _, v := range s.Volumes {
		if v.Status.State == longhorn.VolumeStateAttached && v.Status.Robustness != longhorn.VolumeRobustnessHealthy {
			return fmt.Sprintf("volume %s is %s", v.Name, v.Status.Robustness)
		}
	}
	return ""
}
