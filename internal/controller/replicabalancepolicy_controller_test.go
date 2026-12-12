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
	"k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	"sigs.k8s.io/controller-runtime/pkg/metrics"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/yaml"

	shepherdv1alpha1 "github.com/steled/longhorn-shepherd/api/v1alpha1"
)

var _ = Describe("ReplicaBalancePolicy", func() {
	It("rejects what this version does not support", func() {
		no := false
		for _, policy := range []*shepherdv1alpha1.ReplicaBalancePolicy{
			{ObjectMeta: metav1.ObjectMeta{Name: "other"}},
			{ObjectMeta: metav1.ObjectMeta{Name: policyName}, Spec: shepherdv1alpha1.ReplicaBalancePolicySpec{DryRun: &no}},
			{ObjectMeta: metav1.ObjectMeta{Name: policyName}, Spec: shepherdv1alpha1.ReplicaBalancePolicySpec{MaxConcurrentMoves: 2}},
		} {
			Expect(apierrors.IsInvalid(k8sClient.Create(ctx, policy))).To(BeTrue(), "%+v", policy)
		}
	})

	// Runs the controller with nothing but the generated ClusterRole.
	It("reports the next move without permission to change Longhorn objects", func() {
		asController := startManager()

		const full, empty = "node-1", "node-2"
		createNode(full)
		createNode(empty)
		createVolume("vol-a", full)
		createVolume("vol-b", full)

		policy := &shepherdv1alpha1.ReplicaBalancePolicy{ObjectMeta: metav1.ObjectMeta{Name: policyName}}
		Expect(k8sClient.Create(ctx, policy)).To(Succeed())
		Expect(*policy.Spec.DryRun).To(BeTrue())
		Expect(policy.Spec.StabilizationWindow.Duration).To(Equal(30 * time.Minute))
		Expect(policy.Spec.MaxSkew).To(BeEquivalentTo(1))

		get := func(g Gomega) shepherdv1alpha1.ReplicaBalancePolicyStatus {
			var current shepherdv1alpha1.ReplicaBalancePolicy
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(policy), &current)).To(Succeed())
			return current.Status
		}
		Eventually(func(g Gomega) {
			status := get(g)
			g.Expect(status.PlannedMove).To(Equal(&shepherdv1alpha1.PlannedMove{Volume: "vol-a", From: full, To: empty}))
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

		By("reacting to a change of a Longhorn object")
		var volume longhorn.Volume
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: longhornNamespace, Name: "vol-a"}, &volume)).To(Succeed())
		volume.Status.Robustness = longhorn.VolumeRobustnessDegraded
		Expect(k8sClient.Status().Update(ctx, &volume)).To(Succeed())
		Eventually(func(g Gomega) {
			status := get(g)
			g.Expect(status.PlannedMove).To(BeNil())
			g.Expect(status.Conditions).To(ContainElement(HaveField("Reason", "VolumeNotHealthy")))
		}).Should(Succeed())

		for what, err := range map[string]error{
			"update":        asController.Update(ctx, &volume),
			"status update": asController.Status().Update(ctx, &volume),
			"delete":        asController.Delete(ctx, &volume),
		} {
			Expect(apierrors.IsForbidden(err)).To(BeTrue(), "%s of a volume: %v", what, err)
		}
	})
})

// startManager runs the controller as a user with the generated permissions only
// and returns a client with those permissions.
func startManager() client.Client {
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
			Expect(k8sClient.Create(ctx, &role)).To(Succeed())
			Expect(k8sClient.Create(ctx, &rbacv1.RoleBinding{
				ObjectMeta: meta, RoleRef: roleRef(kind, role.Name), Subjects: subjects,
			})).To(Succeed())
			continue
		}
		// Longhorn's objects must only be readable in Longhorn's namespace.
		Expect(role.Rules).NotTo(ContainElement(HaveField("APIGroups", ContainElement("longhorn.io"))))
		Expect(k8sClient.Create(ctx, &rbacv1.ClusterRole{ObjectMeta: meta, Rules: role.Rules})).To(Succeed())
		Expect(k8sClient.Create(ctx, &rbacv1.ClusterRoleBinding{
			ObjectMeta: meta, RoleRef: roleRef(kind, role.Name), Subjects: subjects,
		})).To(Succeed())
	}
	Expect(kinds).To(HaveLen(2))
	user, err := testEnv.AddUser(envtest.User{Name: "shepherd"}, nil)
	Expect(err).NotTo(HaveOccurred())

	mgr, err := ctrl.NewManager(user.Config(), ctrl.Options{
		Scheme:  scheme.Scheme,
		Cache:   CacheOptions(longhornNamespace),
		Metrics: metricsserver.Options{BindAddress: "0"},
	})
	Expect(err).NotTo(HaveOccurred())
	Expect((&ReplicaBalancePolicyReconciler{
		Client:            mgr.GetClient(),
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
	DeferCleanup(func() {
		stop()
		Eventually(done, "30s").Should(BeClosed())
	})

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

	conditions := func(types ...string) []longhorn.Condition {
		out := make([]longhorn.Condition, 0, len(types))
		for _, t := range types {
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

// createVolume creates an attached, healthy volume with two replicas. Its second
// replica has no node, so that only the given node counts.
func createVolume(name, node string) {
	meta := func(suffix string) metav1.ObjectMeta {
		return metav1.ObjectMeta{Name: name + suffix, Namespace: longhornNamespace}
	}
	volume := &longhorn.Volume{ObjectMeta: meta(""), Spec: longhorn.VolumeSpec{
		NumberOfReplicas: 2,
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

	replica := &longhorn.Replica{ObjectMeta: meta("-r")}
	replica.Spec.VolumeName = name
	replica.Spec.DataEngine = longhorn.DataEngineTypeV1
	replica.Spec.NodeID = node
	replica.Spec.HealthyAt = time.Now().UTC().Format(time.RFC3339)
	Expect(k8sClient.Create(ctx, replica)).To(Succeed())
	replica.Status.CurrentState = longhorn.InstanceStateRunning
	Expect(k8sClient.Status().Update(ctx, replica)).To(Succeed())
}
