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
	"k8s.io/apimachinery/pkg/types"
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

// ReplicaBalancePolicyReconciler reports how replicas are distributed and which
// move would come next. It never writes to Longhorn or Kubernetes objects other
// than the policy status and events.
type ReplicaBalancePolicyReconciler struct {
	client.Client
	Recorder          events.EventRecorder
	LonghornNamespace string
}

// +kubebuilder:rbac:groups=shepherd.steled.github.io,resources=replicabalancepolicies,verbs=get;list;watch
// +kubebuilder:rbac:groups=shepherd.steled.github.io,resources=replicabalancepolicies/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=longhorn.io,namespace=longhorn,resources=nodes;volumes;replicas;engines,verbs=get;list;watch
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
	}}
}

// Reconcile computes the plan from the current objects and records it.
func (r *ReplicaBalancePolicyReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var policy shepherdv1alpha1.ReplicaBalancePolicy
	if err := r.Get(ctx, req.NamespacedName, &policy); err != nil {
		if apierrors.IsNotFound(err) {
			planMetrics.set(nil)
		}
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	var (
		kubeNodes corev1.NodeList
		nodes     longhorn.NodeList
		volumes   longhorn.VolumeList
		replicas  longhorn.ReplicaList
		engines   longhorn.EngineList
	)
	if err := r.List(ctx, &kubeNodes); err != nil {
		return ctrl.Result{}, err
	}
	for _, list := range []client.ObjectList{&nodes, &volumes, &replicas, &engines} {
		if err := r.List(ctx, list, client.InNamespace(r.LonghornNamespace)); err != nil {
			return ctrl.Result{}, err
		}
	}

	var window time.Duration
	if policy.Spec.StabilizationWindow != nil {
		window = policy.Spec.StabilizationWindow.Duration
	}
	plan := balance.Plan(balance.State{
		Now:                 time.Now(),
		StabilizationWindow: window,
		MaxSkew:             int(policy.Spec.MaxSkew),
		KubeNodes:           kubeNodes.Items,
		Nodes:               nodes.Items,
		Volumes:             volumes.Items,
		Replicas:            replicas.Items,
		Engines:             engines.Items,
	})

	planMetrics.set(&plan)
	if err := r.record(ctx, &policy, plan); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{RequeueAfter: plan.RequeueAfter}, nil
}

// record writes the plan to the status and emits an event for a new move.
func (r *ReplicaBalancePolicyReconciler) record(ctx context.Context, policy *shepherdv1alpha1.ReplicaBalancePolicy, plan balance.Result) error {
	old := policy.Status.DeepCopy()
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
	meta.SetStatusCondition(&status.Conditions, metav1.Condition{
		Type:               shepherdv1alpha1.ConditionMovePlanned,
		Status:             planned,
		Reason:             string(plan.Reason),
		Message:            plan.Message,
		ObservedGeneration: policy.Generation,
	})

	if equality.Semantic.DeepEqual(old, status) {
		return nil
	}
	if err := r.Status().Update(ctx, policy); err != nil {
		return err
	}
	if status.PlannedMove != nil && !equality.Semantic.DeepEqual(old.PlannedMove, status.PlannedMove) {
		r.Recorder.Eventf(policy, nil, corev1.EventTypeNormal, string(plan.Reason), "Plan", "%s (dry run)", plan.Message)
	}
	return nil
}

// SetupWithManager sets up the controller with the Manager.
func (r *ReplicaBalancePolicyReconciler) SetupWithManager(mgr ctrl.Manager) error {
	toPolicy := handler.EnqueueRequestsFromMapFunc(func(context.Context, client.Object) []reconcile.Request {
		return []reconcile.Request{{NamespacedName: types.NamespacedName{Name: policyName}}}
	})
	return ctrl.NewControllerManagedBy(mgr).
		For(&shepherdv1alpha1.ReplicaBalancePolicy{}).
		Watches(&corev1.Node{}, toPolicy).
		Watches(&longhorn.Node{}, toPolicy).
		Watches(&longhorn.Volume{}, toPolicy).
		Watches(&longhorn.Replica{}, toPolicy).
		Watches(&longhorn.Engine{}, toPolicy).
		Named("replicabalancepolicy").
		Complete(r)
}
