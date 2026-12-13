package controller

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"time"

	longhorn "github.com/longhorn/longhorn-manager/k8s/pkg/apis/longhorn/v1beta2"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/prometheus/client_golang/prometheus/testutil"
	corev1 "k8s.io/api/core/v1"
	eventsv1 "k8s.io/api/events/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	"sigs.k8s.io/controller-runtime/pkg/metrics"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/yaml"

	shepherdv1alpha1 "github.com/steled/longhorn-shepherd/api/v1alpha1"
	"github.com/steled/longhorn-shepherd/internal/balance"
)

const firstVolume = "vol-a"

var _ = Describe("ReplicaBalancePolicy", func() {
	It("rejects what this version does not support", func() {
		for _, policy := range []*shepherdv1alpha1.ReplicaBalancePolicy{
			{ObjectMeta: metav1.ObjectMeta{Name: "other"}},
			{ObjectMeta: metav1.ObjectMeta{Name: policyName}, Spec: shepherdv1alpha1.ReplicaBalancePolicySpec{MaxConcurrentMoves: 2}},
		} {
			Expect(apierrors.IsInvalid(k8sClient.Create(ctx, policy))).To(BeTrue(), "%+v", policy)
		}
	})

	It("defaults to a dry run with a 30 minute window", func() {
		policy := &shepherdv1alpha1.ReplicaBalancePolicy{ObjectMeta: metav1.ObjectMeta{Name: policyName}}
		Expect(k8sClient.Create(ctx, policy)).To(Succeed())
		DeferCleanup(deleteAll)
		Expect(*policy.Spec.DryRun).To(BeTrue())
		Expect(policy.Spec.StabilizationWindow.Duration).To(Equal(30 * time.Minute))
		Expect(policy.Spec.MaxSkew).To(BeEquivalentTo(1))
	})

	// Runs the controller with nothing but the generated roles.
	It("only reports the next move in a dry run", func() {
		DeferCleanup(deleteAll)
		asController := startManager()

		const full, empty = "node-1", "node-2"
		createNode(full)
		createNode(empty)
		createVolume(firstVolume, full)
		createVolume("vol-b", full)

		policy := newPolicy(true)

		get := func(g Gomega) shepherdv1alpha1.ReplicaBalancePolicyStatus {
			var current shepherdv1alpha1.ReplicaBalancePolicy
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(policy), &current)).To(Succeed())
			return current.Status
		}
		Eventually(func(g Gomega) {
			status := get(g)
			g.Expect(status.PlannedMove).To(Equal(&shepherdv1alpha1.PlannedMove{Volume: firstVolume, From: full, To: empty}))
			g.Expect(status.Nodes).To(Equal([]shepherdv1alpha1.NodeReplicas{{Name: full, Replicas: 2}, {Name: empty}}))
		}).Should(Succeed())

		Eventually(func(g Gomega) {
			var list eventsv1.EventList
			g.Expect(k8sClient.List(ctx, &list)).To(Succeed())
			g.Expect(list.Items).To(ContainElement(HaveField("Note",
				"move a replica of volume vol-a from node-1 to node-2 (dry run)")))
		}).Should(Succeed())

		Eventually(func() error {
			return testutil.GatherAndCompare(metrics.Registry, strings.NewReader(`
# HELP longhorn_shepherd_replica_skew Difference in replica count between the most and the least loaded node.
# TYPE longhorn_shepherd_replica_skew gauge
longhorn_shepherd_replica_skew 2
`), "longhorn_shepherd_replica_skew")
		}).Should(Succeed())

		var volume longhorn.Volume
		Consistently(func(g Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: longhornNamespace, Name: firstVolume}, &volume)).To(Succeed())
			g.Expect(volume.Annotations).To(BeEmpty())
			g.Expect(volume.Spec.NumberOfReplicas).To(Equal(2))
		}, "1s").Should(Succeed())

		By("reacting to a change of a Longhorn object")
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: longhornNamespace, Name: firstVolume}, &volume)).To(Succeed())
		volume.Status.Robustness = longhorn.VolumeRobustnessDegraded
		Expect(k8sClient.Status().Update(ctx, &volume)).To(Succeed())
		Eventually(func(g Gomega) {
			status := get(g)
			g.Expect(status.PlannedMove).To(BeNil())
			g.Expect(status.Conditions).To(ContainElement(HaveField("Reason", "VolumeNotHealthy")))
		}).Should(Succeed())

		By("refusing to move with auto-balance enabled")
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: longhornNamespace, Name: firstVolume}, &volume)).To(Succeed())
		volume.Status.Robustness = longhorn.VolumeRobustnessHealthy
		Expect(k8sClient.Status().Update(ctx, &volume)).To(Succeed())
		setSetting := func(value string) {
			var setting longhorn.Setting
			Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: longhornNamespace, Name: autoBalance}, &setting)).To(Succeed())
			setting.Value = value
			Expect(k8sClient.Update(ctx, &setting)).To(Succeed())
		}
		DeferCleanup(setSetting, "disabled")
		setSetting("best-effort")
		Eventually(func(g Gomega) {
			g.Expect(get(g).Conditions).To(ContainElement(HaveField("Reason", "UnsafeLonghornSetting")))
		}).Should(Succeed())

		var replica longhorn.Replica
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: longhornNamespace, Name: "vol-a-node-1"}, &replica)).To(Succeed())
		var node longhorn.Node
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: longhornNamespace, Name: full}, &node)).To(Succeed())
		patch := client.RawPatch(types.MergePatchType, []byte(`{"metadata":{"labels":{"a":"b"}}}`))

		// Patching volumes and deleting replicas is all it may do.
		Expect(asController.Patch(ctx, volume.DeepCopy(), patch, client.DryRunAll)).To(Succeed())
		Expect(asController.Delete(ctx, replica.DeepCopy(), client.DryRunAll)).To(Succeed())
		for what, err := range map[string]error{
			"volume update":        asController.Update(ctx, &volume),
			"volume status update": asController.Status().Update(ctx, &volume),
			"volume delete":        asController.Delete(ctx, &volume),
			"replica update":       asController.Update(ctx, &replica),
			"replica patch":        asController.Patch(ctx, replica.DeepCopy(), patch),
			"node patch":           asController.Patch(ctx, node.DeepCopy(), patch),
		} {
			Expect(apierrors.IsForbidden(err)).To(BeTrue(), "%s: %v", what, err)
		}
	})

	It("raises Longhorn's timeouts while a node is cordoned", func() {
		DeferCleanup(deleteAll)
		const first, second = "node-1", "node-2"
		createNode(first)
		createNode(second)
		createVolume(firstVolume, first, second)
		interval := &longhorn.Setting{
			ObjectMeta: metav1.ObjectMeta{Name: balance.SettingReplenishmentWait, Namespace: longhornNamespace},
			Value:      "420",
		}
		Expect(k8sClient.Create(ctx, interval)).To(Succeed())
		DeferCleanup(func() { Expect(k8sClient.Delete(ctx, interval)).To(Succeed()) })

		asController := startManager()
		policy := newPolicy(false)
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(policy), policy)).To(Succeed())
		policy.Spec.Maintenance = &shepherdv1alpha1.MaintenanceSpec{}
		Expect(k8sClient.Update(ctx, policy)).To(Succeed())
		Expect(policy.Spec.Maintenance.ReplenishmentWaitInterval.Duration).To(Equal(time.Hour))

		cordon := func(on bool) {
			var node corev1.Node
			Expect(k8sClient.Get(ctx, client.ObjectKey{Name: first}, &node)).To(Succeed())
			node.Spec.Unschedulable = on
			Expect(k8sClient.Update(ctx, &node)).To(Succeed())
		}
		expect := func(value string, stale int) {
			Eventually(func(g Gomega) {
				var setting longhorn.Setting
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(interval), &setting)).To(Succeed())
				g.Expect(setting.Value).To(Equal(value))
				var volume longhorn.Volume
				g.Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: longhornNamespace, Name: firstVolume}, &volume)).To(Succeed())
				g.Expect(volume.Spec.StaleReplicaTimeout).To(Equal(stale))
			}).Should(Succeed())
		}

		cordon(true)
		expect("3600", 240)
		cordon(false)
		expect("420", 30)

		// No other setting may be changed.
		var other longhorn.Setting
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: longhornNamespace, Name: autoBalance}, &other)).To(Succeed())
		patch := client.RawPatch(types.MergePatchType, []byte(`{"value":"best-effort"}`))
		Expect(apierrors.IsForbidden(asController.Patch(ctx, &other, patch, client.DryRunAll))).To(BeTrue())
	})

	It("tries another volume after a move was aborted", func() {
		DeferCleanup(deleteAll)
		const full, other, empty = "node-1", "node-3", "node-2"
		for _, node := range []string{full, other, empty} {
			createNode(node)
		}
		createVolume(firstVolume, full, other)
		createVolume("vol-b", full, other)
		volume := func(g Gomega, name string) longhorn.Volume {
			var v longhorn.Volume
			g.Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: longhornNamespace, Name: name}, &v)).To(Succeed())
			return v
		}

		startManager()
		newPolicy(false)
		Eventually(func(g Gomega) {
			g.Expect(volume(g, firstVolume).Annotations).To(HaveKey(balance.AnnotationMoveFrom))
		}).Should(Succeed())

		By("finding no node for the third replica")
		v := volume(Default, firstVolume)
		v.Status.Robustness = longhorn.VolumeRobustnessDegraded
		v.Status.Conditions = []longhorn.Condition{{
			Type: longhorn.VolumeConditionTypeScheduled, Status: longhorn.ConditionStatusFalse,
			Reason: longhorn.VolumeConditionReasonReplicaSchedulingFailure,
		}}
		Expect(k8sClient.Status().Update(ctx, &v)).To(Succeed())
		Eventually(func(g Gomega) {
			g.Expect(volume(g, firstVolume).Annotations).NotTo(HaveKey(balance.AnnotationMoveFrom))
		}).Should(Succeed())
		setRobustness(firstVolume, longhorn.VolumeRobustnessHealthy)

		Eventually(func(g Gomega) {
			g.Expect(volume(g, "vol-b").Annotations).To(HaveKey(balance.AnnotationMoveFrom))
		}).Should(Succeed())
		Expect(volume(Default, firstVolume).Annotations).NotTo(HaveKey(balance.AnnotationMoveFrom))
	})

	It("gives a move up after moveTimeout", func() {
		DeferCleanup(deleteAll)
		const full, other, empty = "node-1", "node-3", "node-2"
		for _, node := range []string{full, other, empty} {
			createNode(node)
		}
		createVolume(firstVolume, full, other)
		createVolume("vol-b", full, other)
		volume := func(g Gomega, name string) longhorn.Volume {
			var v longhorn.Volume
			g.Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: longhornNamespace, Name: name}, &v)).To(Succeed())
			return v
		}

		startManager()
		newPolicy(false, func(p *shepherdv1alpha1.ReplicaBalancePolicy) {
			p.Spec.MoveTimeout = &metav1.Duration{Duration: 3 * time.Second}
		})
		Eventually(func(g Gomega) {
			g.Expect(volume(g, firstVolume).Annotations).To(HaveKey(balance.AnnotationMoveStarted))
		}).Should(Succeed())

		By("building a replica that never gets healthy")
		unfinished := &longhorn.Replica{ObjectMeta: metav1.ObjectMeta{Name: "unfinished", Namespace: longhornNamespace}}
		unfinished.Spec.VolumeName = firstVolume
		unfinished.Spec.DataEngine = longhorn.DataEngineTypeV1
		unfinished.Spec.NodeID = empty
		Expect(k8sClient.Create(ctx, unfinished)).To(Succeed())

		Eventually(func(g Gomega) {
			err := k8sClient.Get(ctx, client.ObjectKeyFromObject(unfinished), &longhorn.Replica{})
			g.Expect(apierrors.IsNotFound(err)).To(BeTrue())
			v := volume(g, firstVolume)
			g.Expect(v.Spec.NumberOfReplicas).To(Equal(2))
			g.Expect(v.Annotations).NotTo(HaveKey(balance.AnnotationMoveFrom))
			g.Expect(v.Annotations).NotTo(HaveKey(balance.AnnotationMoveStarted))
			g.Expect(volume(g, "vol-b").Annotations).To(HaveKey(balance.AnnotationMoveFrom))
		}, "10s").Should(Succeed())
		for _, node := range []string{full, other} {
			key := client.ObjectKey{Namespace: longhornNamespace, Name: firstVolume + "-" + node}
			Expect(k8sClient.Get(ctx, key, &longhorn.Replica{})).To(Succeed())
		}
	})

	// envtest runs no Longhorn, so the test does what Longhorn would do.
	It("moves a replica, also across a restart", func() {
		DeferCleanup(deleteAll)
		const full, other, empty = "node-1", "node-3", "node-2"
		for _, node := range []string{full, other, empty} {
			createNode(node)
		}
		createVolume(firstVolume, full, other)
		createVolume("vol-b", full, other)
		key := func(name string) client.ObjectKey {
			return client.ObjectKey{Namespace: longhornNamespace, Name: name}
		}
		volume := func(g Gomega) longhorn.Volume {
			var v longhorn.Volume
			g.Expect(k8sClient.Get(ctx, key(firstVolume), &v)).To(Succeed())
			return v
		}

		stopFirst := func() {}
		startManager(func(stop func()) { stopFirst = stop })
		newPolicy(false)

		By("marking the volume and asking for a third replica in one write")
		Eventually(func(g Gomega) {
			v := volume(g)
			g.Expect(v.Annotations).To(HaveKeyWithValue(balance.AnnotationMoveFrom, full))
			g.Expect(v.Spec.NumberOfReplicas).To(Equal(3))
		}).Should(Succeed())
		setRobustness(firstVolume, longhorn.VolumeRobustnessDegraded)
		var doomed longhorn.Replica
		Expect(k8sClient.Get(ctx, key("vol-a-"+full), &doomed)).To(Succeed())
		doomed.Finalizers = []string{"longhorn.io"}
		Expect(k8sClient.Update(ctx, &doomed)).To(Succeed())

		By("restarting while the replica is being built")
		stopFirst()
		startManager()
		createReplica(firstVolume, empty)
		Consistently(func(g Gomega) {
			g.Expect(volume(g).Spec.NumberOfReplicas).To(Equal(3))
		}, "1s").Should(Succeed())

		By("going back to two replicas once the new one is healthy")
		setRobustness(firstVolume, longhorn.VolumeRobustnessHealthy)
		Eventually(func(g Gomega) {
			g.Expect(volume(g).Spec.NumberOfReplicas).To(Equal(2))
		}).Should(Succeed())

		By("deleting the replica on the source node, which a finalizer keeps for a while")
		Eventually(func(g Gomega) {
			g.Expect(k8sClient.Get(ctx, key("vol-a-"+full), &doomed)).To(Succeed())
			g.Expect(doomed.DeletionTimestamp).NotTo(BeNil())
		}).Should(Succeed())
		Consistently(func(g Gomega) {
			g.Expect(volume(g).Annotations).To(HaveKey(balance.AnnotationMoveFrom))
		}, "1s").Should(Succeed())
		doomed.Finalizers = nil
		Expect(k8sClient.Update(ctx, &doomed)).To(Succeed())
		Expect(k8sClient.Get(ctx, key("vol-a-"+other), &longhorn.Replica{})).To(Succeed())
		Expect(k8sClient.Get(ctx, key("vol-a-"+empty), &longhorn.Replica{})).To(Succeed())

		By("removing the mark")
		Eventually(func(g Gomega) {
			g.Expect(volume(g).Annotations).NotTo(HaveKey(balance.AnnotationMoveFrom))
		}).Should(Succeed())
		var untouched longhorn.Volume
		Expect(k8sClient.Get(ctx, key("vol-b"), &untouched)).To(Succeed())
		Expect(untouched.Annotations).To(BeEmpty())
		Expect(untouched.Spec.NumberOfReplicas).To(Equal(2))
	})
})

func newPolicy(dryRun bool, change ...func(*shepherdv1alpha1.ReplicaBalancePolicy)) *shepherdv1alpha1.ReplicaBalancePolicy {
	policy := &shepherdv1alpha1.ReplicaBalancePolicy{
		ObjectMeta: metav1.ObjectMeta{Name: policyName},
		Spec: shepherdv1alpha1.ReplicaBalancePolicySpec{
			DryRun: &dryRun, StabilizationWindow: &metav1.Duration{},
		},
	}
	for _, c := range change {
		c(policy)
	}
	Expect(k8sClient.Create(ctx, policy)).To(Succeed())
	return policy
}

func deleteAll() {
	Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, &shepherdv1alpha1.ReplicaBalancePolicy{
		ObjectMeta: metav1.ObjectMeta{Name: policyName},
	}))).To(Succeed())
	for _, obj := range []client.Object{&longhorn.Node{}, &longhorn.Volume{}, &longhorn.Replica{}, &longhorn.Engine{}} {
		Expect(k8sClient.DeleteAllOf(ctx, obj, client.InNamespace(longhornNamespace))).To(Succeed())
	}
	Expect(k8sClient.DeleteAllOf(ctx, &corev1.Node{})).To(Succeed())
	for _, obj := range []client.Object{&rbacv1.Role{}, &rbacv1.RoleBinding{}} {
		Expect(k8sClient.DeleteAllOf(ctx, obj, client.InNamespace(longhornNamespace))).To(Succeed())
	}
	for _, obj := range []client.Object{&rbacv1.ClusterRole{}, &rbacv1.ClusterRoleBinding{}} {
		Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, named(obj, "manager-role")))).To(Succeed())
	}
}

func named(obj client.Object, name string) client.Object {
	obj.SetName(name)
	return obj
}

func setRobustness(name string, robustness longhorn.VolumeRobustness) {
	var volume longhorn.Volume
	Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: longhornNamespace, Name: name}, &volume)).To(Succeed())
	volume.Status.Robustness = robustness
	Expect(k8sClient.Status().Update(ctx, &volume)).To(Succeed())
}

// createReplica creates a healthy replica and adds it to the volume's engine.
func createReplica(volume, node string) {
	replica := &longhorn.Replica{ObjectMeta: metav1.ObjectMeta{Name: volume + "-" + node, Namespace: longhornNamespace}}
	replica.Spec.VolumeName = volume
	replica.Spec.DataEngine = longhorn.DataEngineTypeV1
	replica.Spec.NodeID = node
	replica.Spec.HealthyAt = time.Now().UTC().Format(time.RFC3339)
	Expect(k8sClient.Create(ctx, replica)).To(Succeed())
	replica.Status.CurrentState = longhorn.InstanceStateRunning
	Expect(k8sClient.Status().Update(ctx, replica)).To(Succeed())

	var engine longhorn.Engine
	Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: longhornNamespace, Name: volume + "-e"}, &engine)).To(Succeed())
	if engine.Status.ReplicaModeMap == nil {
		engine.Status.ReplicaModeMap = map[string]longhorn.ReplicaMode{}
	}
	engine.Status.ReplicaModeMap[replica.Name] = longhorn.ReplicaModeRW
	Expect(k8sClient.Status().Update(ctx, &engine)).To(Succeed())
}

// startManager runs the controller as a user with the generated permissions only
// and returns a client with those permissions. onStart receives a function that
// stops the manager.
func startManager(onStart ...func(stop func())) client.Client {
	manifest, err := os.ReadFile(filepath.Join("..", "..", "config", "rbac", "role.yaml"))
	Expect(err).NotTo(HaveOccurred())
	subjects := []rbacv1.Subject{{APIGroup: rbacv1.GroupName, Kind: rbacv1.UserKind, Name: "shepherd"}}
	roleRef := func(kind, name string) rbacv1.RoleRef {
		return rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: kind, Name: name}
	}

	kinds := map[string]bool{}
	for doc := range strings.SplitSeq(string(manifest), "\n---\n") {
		var role rbacv1.Role
		Expect(yaml.Unmarshal([]byte(doc), &role)).To(Succeed())
		if role.Kind == "" {
			continue
		}
		kind := role.Kind // Create clears it
		kinds[kind] = true
		meta := metav1.ObjectMeta{Name: role.Name, Namespace: role.Namespace}
		if kind == "Role" {
			Expect(client.IgnoreAlreadyExists(k8sClient.Create(ctx, &role))).To(Succeed())
			Expect(client.IgnoreAlreadyExists(k8sClient.Create(ctx, &rbacv1.RoleBinding{
				ObjectMeta: meta, RoleRef: roleRef(kind, role.Name), Subjects: subjects,
			}))).To(Succeed())
			continue
		}
		// Longhorn's objects must only be readable in Longhorn's namespace.
		Expect(role.Rules).NotTo(ContainElement(HaveField("APIGroups", ContainElement("longhorn.io"))))
		Expect(client.IgnoreAlreadyExists(k8sClient.Create(ctx, &rbacv1.ClusterRole{ObjectMeta: meta, Rules: role.Rules}))).To(Succeed())
		Expect(client.IgnoreAlreadyExists(k8sClient.Create(ctx, &rbacv1.ClusterRoleBinding{
			ObjectMeta: meta, RoleRef: roleRef(kind, role.Name), Subjects: subjects,
		}))).To(Succeed())
	}
	Expect(kinds).To(HaveLen(2))
	user, err := testEnv.AddUser(envtest.User{Name: "shepherd"}, nil)
	Expect(err).NotTo(HaveOccurred())

	mgr, err := ctrl.NewManager(user.Config(), ctrl.Options{
		Scheme:  scheme.Scheme,
		Cache:   CacheOptions(longhornNamespace),
		Metrics: metricsserver.Options{BindAddress: "0"},
		// one manager per test, and two in the restart test
		Controller: config.Controller{SkipNameValidation: new(true)},
	})
	Expect(err).NotTo(HaveOccurred())
	Expect((&ReplicaBalancePolicyReconciler{
		Client:            mgr.GetClient(),
		APIReader:         mgr.GetAPIReader(),
		Recorder:          mgr.GetEventRecorder("longhorn-shepherd"),
		LonghornNamespace: longhornNamespace,
	}).SetupWithManager(mgr)).To(Succeed())

	managerCtx, stop := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer GinkgoRecover()
		defer close(done)
		Expect(mgr.Start(managerCtx)).To(Succeed())
	}()
	shutdown := func() {
		stop()
		Eventually(done, "30s").Should(BeClosed())
	}
	DeferCleanup(shutdown)
	for _, f := range onStart {
		f(shutdown)
	}

	c, err := client.New(user.Config(), client.Options{Scheme: scheme.Scheme})
	Expect(err).NotTo(HaveOccurred())
	return c
}

// createNode creates a Kubernetes and a Longhorn node, ready for an hour.
func createNode(name string) {
	since := time.Now().Add(-time.Hour).UTC()
	kubeNode := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name}}
	Expect(k8sClient.Create(ctx, kubeNode)).To(Succeed())
	// The API server taints new nodes as not ready; only the status matters here.
	kubeNode.Status.Conditions = []corev1.NodeCondition{{
		Type: corev1.NodeReady, Status: corev1.ConditionTrue, LastTransitionTime: metav1.NewTime(since),
	}}
	Expect(k8sClient.Status().Update(ctx, kubeNode)).To(Succeed())

	conditions := func(conditionTypes ...string) []longhorn.Condition {
		out := make([]longhorn.Condition, 0, len(conditionTypes))
		for _, t := range conditionTypes {
			out = append(out, longhorn.Condition{
				Type: t, Status: longhorn.ConditionStatusTrue, LastTransitionTime: since.Format(time.RFC3339),
			})
		}
		return out
	}
	node := &longhorn.Node{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: longhornNamespace},
		Spec: longhorn.NodeSpec{
			AllowScheduling: true,
			Disks:           map[string]longhorn.DiskSpec{"disk": {Type: longhorn.DiskTypeFilesystem, AllowScheduling: true, Tags: []string{}}},
			Tags:            []string{},
		},
	}
	Expect(k8sClient.Create(ctx, node)).To(Succeed())
	node.Status = longhorn.NodeStatus{
		Conditions: conditions(longhorn.NodeConditionTypeReady, longhorn.NodeConditionTypeSchedulable),
		DiskStatus: map[string]*longhorn.DiskStatus{"disk": {
			Conditions: conditions(longhorn.DiskConditionTypeReady, longhorn.DiskConditionTypeSchedulable),
		}},
	}
	Expect(k8sClient.Status().Update(ctx, node)).To(Succeed())
}

// createVolume creates an attached, healthy volume that wants two replicas, with
// one healthy replica on each of the given nodes.
func createVolume(name string, nodes ...string) {
	meta := func(suffix string) metav1.ObjectMeta {
		return metav1.ObjectMeta{Name: name + suffix, Namespace: longhornNamespace}
	}
	volume := &longhorn.Volume{ObjectMeta: meta(""), Spec: longhorn.VolumeSpec{
		NumberOfReplicas:    2,
		StaleReplicaTimeout: 30,
		// the CRD rejects empty enum values
		AccessMode:                  longhorn.AccessModeReadWriteOnce,
		BackupBlockSize:             2 * 1024 * 1024,
		BackupCompressionMethod:     longhorn.BackupCompressionMethodLz4,
		DataEngine:                  longhorn.DataEngineTypeV1,
		DataLocality:                longhorn.DataLocalityDisabled,
		FreezeFilesystemForSnapshot: longhorn.FreezeFilesystemForSnapshotDefault,
		OfflineRebuilding:           longhorn.VolumeOfflineRebuildingIgnored,
		ReplicaAutoBalance:          longhorn.ReplicaAutoBalanceIgnored,
		ReplicaDiskSoftAntiAffinity: longhorn.ReplicaDiskSoftAntiAffinityDefault,
		ReplicaSoftAntiAffinity:     longhorn.ReplicaSoftAntiAffinityDefault,
		ReplicaZoneSoftAntiAffinity: longhorn.ReplicaZoneSoftAntiAffinityDefault,
		RestoreVolumeRecurringJob:   longhorn.RestoreVolumeRecurringJobDefault,
		SnapshotDataIntegrity:       longhorn.SnapshotDataIntegrityIgnored,
		UnmapMarkSnapChainRemoved:   longhorn.UnmapMarkSnapChainRemovedIgnored,
	}}
	Expect(k8sClient.Create(ctx, volume)).To(Succeed())
	volume.Status.State = longhorn.VolumeStateAttached
	volume.Status.Robustness = longhorn.VolumeRobustnessHealthy
	Expect(k8sClient.Status().Update(ctx, volume)).To(Succeed())

	engine := &longhorn.Engine{ObjectMeta: meta("-e")}
	engine.Spec.VolumeName = name
	engine.Spec.DataEngine = longhorn.DataEngineTypeV1
	engine.Spec.Frontend = longhorn.VolumeFrontendBlockDev
	Expect(k8sClient.Create(ctx, engine)).To(Succeed())
	for _, node := range nodes {
		createReplica(name, node)
	}
}
