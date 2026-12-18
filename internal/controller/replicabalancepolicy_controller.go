package controller

import (
	"context"
	"time"

	longhorn "github.com/longhorn/longhorn-manager/k8s/pkg/apis/longhorn/v1beta2"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	shepherdv1alpha1 "github.com/steled/longhorn-shepherd/api/v1alpha1"
	"github.com/steled/longhorn-shepherd/internal/balance"
)

// policyName is the only name the CRD allows.
const policyName = "default"

// ReplicaBalancePolicyReconciler reports how replicas are distributed and, with
// dryRun off, moves them and raises Longhorn's timeouts during a maintenance. Of
// Longhorn's objects it only patches volumes and one setting, and deletes
// replicas.
type ReplicaBalancePolicyReconciler struct {
	client.Client
	// APIReader reads past the cache; everything is checked with it before a write.
	APIReader         client.Reader
	Recorder          events.EventRecorder
	LonghornNamespace string

	// Both are only kept in memory: after a restart a move starts later, and a
	// volume whose move failed may be tried first again. Reconciles do not run
	// concurrently.
	unbalancedSince time.Time
	aborted         map[string]time.Time
}

// +kubebuilder:rbac:groups=shepherd.steled.github.io,resources=replicabalancepolicies,verbs=get;list;watch
// +kubebuilder:rbac:groups=shepherd.steled.github.io,resources=replicabalancepolicies/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=longhorn.io,namespace=longhorn,resources=nodes;volumes;replicas;engines;settings,verbs=get;list;watch
// +kubebuilder:rbac:groups=longhorn.io,namespace=longhorn,resources=volumes,verbs=patch
// +kubebuilder:rbac:groups=longhorn.io,namespace=longhorn,resources=replicas,verbs=delete
// +kubebuilder:rbac:groups=longhorn.io,namespace=longhorn,resources=settings,resourceNames=replica-replenishment-wait-interval,verbs=patch
// +kubebuilder:rbac:groups="",resources=nodes,verbs=get;list;watch
// +kubebuilder:rbac:groups=events.k8s.io,resources=events,verbs=create;patch

// CacheOptions limits the cached Longhorn objects to Longhorn's namespace.
func CacheOptions(longhornNamespace string) cache.Options {
	inNamespace := cache.ByObject{Namespaces: map[string]cache.Config{longhornNamespace: {}}}
	return cache.Options{ByObject: map[client.Object]cache.ByObject{
		&longhorn.Node{}:    inNamespace,
		&longhorn.Volume{}:  inNamespace,
		&longhorn.Replica{}: inNamespace,
		&longhorn.Engine{}:  inNamespace,
		&longhorn.Setting{}: inNamespace,
	}}
}

// Reconcile computes the plan from the current objects, records it and, with
// dryRun off, does at most one write towards it.
func (r *ReplicaBalancePolicyReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var policy shepherdv1alpha1.ReplicaBalancePolicy
	if err := r.Get(ctx, req.NamespacedName, &policy); err != nil {
		if apierrors.IsNotFound(err) {
			planMetrics.set(nil)
			maintenanceExpired.Set(0)
			r.unbalancedSince = time.Time{}
		}
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	dryRun := policy.Spec.DryRun == nil || *policy.Spec.DryRun

	state, err := r.observe(ctx, r.Client, &policy)
	if err != nil {
		return ctrl.Result{}, err
	}
	plan := balance.Plan(state)
	switch {
	case !plan.Unbalanced:
		r.unbalancedSince = time.Time{}
	case r.unbalancedSince.IsZero():
		r.unbalancedSince = state.Now
	}

	maintenance := balance.Maintain(state)

	planMetrics.set(&plan)
	setMaintenanceMetric(maintenance)
	if err := r.record(ctx, &policy, plan, maintenance, dryRun); err != nil {
		return ctrl.Result{}, err
	}
	switch {
	case dryRun:
	case maintenance.Setting != nil || maintenance.Volume != nil:
		// It comes before a move: it cannot wait.
		if err := r.maintain(ctx, &policy); err != nil {
			return ctrl.Result{}, err
		}
	case plan.Move != nil || plan.Step != nil:
		if err := r.act(ctx, &policy, plan); err != nil {
			return ctrl.Result{}, err
		}
	}
	return ctrl.Result{RequeueAfter: sooner(plan.RequeueAfter, maintenance.RequeueAfter)}, nil
}

// sooner returns the shorter of the two waits that is set.
func sooner(a, b time.Duration) time.Duration {
	if a <= 0 || (b > 0 && b < a) {
		return b
	}
	return a
}

// observe reads everything a decision is based on.
func (r *ReplicaBalancePolicyReconciler) observe(ctx context.Context, reader client.Reader, policy *shepherdv1alpha1.ReplicaBalancePolicy) (balance.State, error) {
	var (
		kubeNodes corev1.NodeList
		nodes     longhorn.NodeList
		volumes   longhorn.VolumeList
		replicas  longhorn.ReplicaList
		engines   longhorn.EngineList
		settings  longhorn.SettingList
	)
	if err := reader.List(ctx, &kubeNodes); err != nil {
		return balance.State{}, err
	}
	for _, list := range []client.ObjectList{&nodes, &volumes, &replicas, &engines, &settings} {
		if err := reader.List(ctx, list, client.InNamespace(r.LonghornNamespace)); err != nil {
			return balance.State{}, err
		}
	}

	var window time.Duration
	if policy.Spec.StabilizationWindow != nil {
		window = policy.Spec.StabilizationWindow.Duration
	}
	var moveTimeout time.Duration
	if policy.Spec.MoveTimeout != nil {
		moveTimeout = policy.Spec.MoveTimeout.Duration
	}
	var maintenance *balance.Maintenance
	if m := policy.Spec.Maintenance; m != nil {
		maintenance = &balance.Maintenance{}
		if m.ReplenishmentWaitInterval != nil {
			maintenance.Wait = m.ReplenishmentWaitInterval.Duration
		}
		if m.MaxDuration != nil {
			maintenance.Max = m.MaxDuration.Duration
		}
	}
	return balance.State{
		Maintenance:         maintenance,
		Now:                 time.Now(),
		StabilizationWindow: window,
		MaxSkew:             int(policy.Spec.MaxSkew),
		MoveTimeout:         moveTimeout,
		UnbalancedSince:     r.unbalancedSince,
		Aborted:             r.aborted,
		KubeNodes:           kubeNodes.Items,
		Nodes:               nodes.Items,
		Volumes:             volumes.Items,
		Replicas:            replicas.Items,
		Engines:             engines.Items,
		Settings:            settings.Items,
	}, nil
}

// record writes the plan to the status and emits an event for a new move.
func (r *ReplicaBalancePolicyReconciler) record(ctx context.Context, policy *shepherdv1alpha1.ReplicaBalancePolicy,
	plan balance.Result, maintenance balance.MaintenanceResult, dryRun bool,
) error {
	before := policy.DeepCopy()
	old := before.Status.DeepCopy()
	status := &policy.Status

	status.ObservedGeneration = policy.Generation
	status.Nodes = nil
	for _, c := range plan.Counts {
		status.Nodes = append(status.Nodes, shepherdv1alpha1.NodeReplicas{Name: c.Node, Replicas: int32(c.Replicas)})
	}
	status.PlannedMove = nil
	planned := metav1.ConditionFalse
	if m := plan.Move; m != nil {
		status.PlannedMove = &shepherdv1alpha1.PlannedMove{Volume: m.Volume, From: m.From, To: m.To}
		planned = metav1.ConditionTrue
	}
	message := plan.Message
	switch {
	case dryRun && plan.Reason == balance.ReasonMoveInProgress:
		message += " (paused, dry run)"
	case dryRun && plan.Move != nil:
		message += " (dry run)"
	}
	meta.SetStatusCondition(&status.Conditions, metav1.Condition{
		Type:               shepherdv1alpha1.ConditionMovePlanned,
		Status:             planned,
		Reason:             string(plan.Reason),
		Message:            message,
		ObservedGeneration: policy.Generation,
	})

	recordMaintenance(policy, maintenance, dryRun)

	if equality.Semantic.DeepEqual(old, status) {
		return nil
	}
	// A patch without the resourceVersion: the operator is the only writer of the status, and the
	// cached policy lags behind its own last write, which made an update fail with a conflict.
	if err := r.Status().Patch(ctx, policy, client.MergeFrom(before)); err != nil {
		return err
	}
	if status.PlannedMove != nil && !equality.Semantic.DeepEqual(old.PlannedMove, status.PlannedMove) {
		r.Recorder.Eventf(policy, nil, corev1.EventTypeNormal, string(plan.Reason), "Plan", "%s", message)
	}
	return nil
}

// recordMaintenance sets the condition, or removes it if there is nothing to say.
func recordMaintenance(policy *shepherdv1alpha1.ReplicaBalancePolicy, m balance.MaintenanceResult, dryRun bool) {
	if policy.Spec.Maintenance == nil && m.Setting == nil && m.Volume == nil {
		meta.RemoveStatusCondition(&policy.Status.Conditions, shepherdv1alpha1.ConditionMaintenance)
		return
	}
	status := metav1.ConditionFalse
	if m.Phase == balance.PhaseActive || m.Phase == balance.PhaseRecovering {
		status = metav1.ConditionTrue
	}
	message := m.Message
	if dryRun && m.Phase != balance.PhaseInactive {
		message += " (dry run, nothing is changed)"
	}
	meta.SetStatusCondition(&policy.Status.Conditions, metav1.Condition{
		Type:               shepherdv1alpha1.ConditionMaintenance,
		Status:             status,
		Reason:             string(m.Phase),
		Message:            message,
		ObservedGeneration: policy.Generation,
	})
}

// SetupWithManager sets up the controller with the Manager.
func (r *ReplicaBalancePolicyReconciler) SetupWithManager(mgr ctrl.Manager) error {
	toPolicy := handler.EnqueueRequestsFromMapFunc(func(context.Context, client.Object) []reconcile.Request {
		return []reconcile.Request{{Name: policyName}}
	})
	return ctrl.NewControllerManagedBy(mgr).
		For(&shepherdv1alpha1.ReplicaBalancePolicy{}).
		Watches(&corev1.Node{}, toPolicy).
		Watches(&longhorn.Node{}, toPolicy).
		Watches(&longhorn.Volume{}, toPolicy).
		Watches(&longhorn.Replica{}, toPolicy).
		Watches(&longhorn.Engine{}, toPolicy).
		Watches(&longhorn.Setting{}, toPolicy).
		Named("replicabalancepolicy").
		Complete(r)
}
