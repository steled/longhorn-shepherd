package controller

import (
	"context"
	"time"

	longhorn "github.com/longhorn/longhorn-manager/k8s/pkg/apis/longhorn/v1beta2"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	shepherdv1alpha1 "github.com/steled/longhorn-shepherd/api/v1alpha1"
	"github.com/steled/longhorn-shepherd/internal/balance"
)

// act does the one write the plan asks for, if the same decision follows from
// objects read past the cache.
func (r *ReplicaBalancePolicyReconciler) act(ctx context.Context, policy *shepherdv1alpha1.ReplicaBalancePolicy, plan balance.Result) error {
	state, err := r.observe(ctx, r.APIReader, policy)
	if err != nil {
		return err
	}
	fresh := balance.Plan(state)

	switch {
	case plan.Move != nil && fresh.Move != nil && *plan.Move == *fresh.Move:
		m := *plan.Move
		err := r.patchVolume(ctx, policy, state, m.Volume, "MoveStarted", fresh.Message, func(v *longhorn.Volume) {
			if v.Annotations == nil {
				v.Annotations = map[string]string{}
			}
			// One patch: there is never a third replica without the mark.
			v.Annotations[balance.AnnotationMoveFrom] = m.From
			v.Annotations[balance.AnnotationMoveStarted] = state.Now.UTC().Format(time.RFC3339)
			v.Spec.NumberOfReplicas++
		})
		if err != nil {
			// Longhorn's webhook rejects some volumes.
			r.putBack(m.Volume)
		}
		return err
	case plan.Step != nil && fresh.Step != nil && *plan.Step == *fresh.Step:
		return r.step(ctx, policy, state, *fresh.Step, fresh.Message)
	}
	// The cache is behind; its next update triggers another reconcile.
	return nil
}

func (r *ReplicaBalancePolicyReconciler) step(ctx context.Context, policy *shepherdv1alpha1.ReplicaBalancePolicy, state balance.State, step balance.Step, message string) error {
	switch step.Action {
	case balance.ActionScaleDown:
		return r.patchVolume(ctx, policy, state, step.Volume, "", message, func(v *longhorn.Volume) {
			v.Spec.NumberOfReplicas--
		})
	case balance.ActionDeleteReplica:
		for _, replica := range state.Replicas {
			if replica.Name != step.Replica {
				continue
			}
			// Delete exactly the replica that was checked.
			err := r.Delete(ctx, &replica, client.Preconditions{UID: &replica.UID, ResourceVersion: &replica.ResourceVersion})
			if err != nil {
				return err
			}
			r.event(policy, corev1.EventTypeNormal, "ReplicaRemoved", message)
		}
		return nil
	case balance.ActionFinish:
		return r.patchVolume(ctx, policy, state, step.Volume, "MoveFinished", message, func(v *longhorn.Volume) {
			delete(v.Annotations, balance.AnnotationMoveFrom)
			delete(v.Annotations, balance.AnnotationMoveStarted)
		})
	case balance.ActionAbort:
		// Wait a whole window before trying again.
		r.unbalancedSince = time.Now()
		r.putBack(step.Volume)
		return r.patchVolume(ctx, policy, state, step.Volume, "MoveAborted", message, func(v *longhorn.Volume) {
			delete(v.Annotations, balance.AnnotationMoveFrom)
			delete(v.Annotations, balance.AnnotationMoveStarted)
			if v.Spec.NumberOfReplicas == 3 {
				v.Spec.NumberOfReplicas = 2
			}
		})
	}
	return nil
}

// putBack makes the volume the last one to be moved again.
func (r *ReplicaBalancePolicyReconciler) putBack(volume string) {
	if r.aborted == nil {
		r.aborted = map[string]time.Time{}
	}
	r.aborted[volume] = time.Now()
}

// maintain writes what the maintenance mode asks for, if the same follows from
// objects read past the cache.
func (r *ReplicaBalancePolicyReconciler) maintain(ctx context.Context, policy *shepherdv1alpha1.ReplicaBalancePolicy) error {
	state, err := r.observe(ctx, r.APIReader, policy)
	if err != nil {
		return err
	}
	m := balance.Maintain(state)

	var before, after client.Object
	switch {
	case m.Setting != nil:
		for _, s := range state.Settings {
			if s.Name == m.Setting.Name {
				before, after = s.DeepCopy(), m.Setting
			}
		}
	case m.Volume != nil:
		for _, v := range state.Volumes {
			if v.Name == m.Volume.Name {
				before, after = v.DeepCopy(), m.Volume
			}
		}
	default:
		return nil
	}
	if err := r.Patch(ctx, after, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{})); err != nil {
		return err
	}

	switch {
	case m.Started:
		r.event(policy, corev1.EventTypeNormal, "MaintenanceStarted", m.Message)
	case m.Ended:
		r.event(policy, corev1.EventTypeNormal, "MaintenanceEnded", m.Message)
	case m.Phase == balance.PhaseExpired && m.Setting != nil:
		r.event(policy, corev1.EventTypeWarning, "MaintenanceExpired", m.Message)
	}
	return nil
}

// patchVolume changes a volume, unless it was changed since it was read. It only
// sends the changed fields, so that fields of a newer Longhorn are kept.
func (r *ReplicaBalancePolicyReconciler) patchVolume(ctx context.Context, policy *shepherdv1alpha1.ReplicaBalancePolicy,
	state balance.State, name, reason, message string, change func(*longhorn.Volume),
) error {
	for _, v := range state.Volumes {
		if v.Name != name {
			continue
		}
		before := v.DeepCopy()
		change(&v)
		if err := r.Patch(ctx, &v, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{})); err != nil {
			return err
		}
		if reason != "" {
			eventType := corev1.EventTypeNormal
			if reason == "MoveAborted" {
				eventType = corev1.EventTypeWarning
			}
			r.event(policy, eventType, reason, message)
		}
	}
	return nil
}

func (r *ReplicaBalancePolicyReconciler) event(policy *shepherdv1alpha1.ReplicaBalancePolicy, eventType, reason, message string) {
	r.Recorder.Eventf(policy, nil, eventType, reason, "Move", "%s", message)
}
