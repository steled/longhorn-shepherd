package controller

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	longhorn "github.com/longhorn/longhorn-manager/k8s/pkg/apis/longhorn/v1beta2"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"

	shepherdv1alpha1 "github.com/steled/longhorn-shepherd/api/v1alpha1"
	// +kubebuilder:scaffold:imports
)

const (
	longhornNamespace = "longhorn"
	autoBalance       = "replica-auto-balance"
)

var (
	ctx       = context.Background()
	testEnv   *envtest.Environment
	k8sClient client.Client
)

func TestControllers(t *testing.T) {
	RegisterFailHandler(Fail)
	SetDefaultEventuallyTimeout(10 * time.Second)

	RunSpecs(t, "Controller Suite")
}

var _ = BeforeSuite(func() {
	logf.SetLogger(zap.New(zap.WriteTo(GinkgoWriter), zap.UseDevMode(true)))

	Expect(shepherdv1alpha1.AddToScheme(scheme.Scheme)).To(Succeed())
	Expect(longhorn.AddToScheme(scheme.Scheme)).To(Succeed())
	// +kubebuilder:scaffold:scheme

	crds := longhornCRDs()

	testEnv = &envtest.Environment{
		CRDDirectoryPaths: []string{
			filepath.Join("..", "..", "config", "crd", "bases"),
			crds,
		},
		ErrorIfCRDPathMissing: true,
	}

	// KUBEBUILDER_ASSETS is set by "make test".
	cfg, err := testEnv.Start()
	Expect(err).NotTo(HaveOccurred())

	k8sClient, err = client.New(cfg, client.Options{Scheme: scheme.Scheme})
	Expect(err).NotTo(HaveOccurred())

	Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: longhornNamespace}})).To(Succeed())
	for name, value := range map[string]string{autoBalance: "disabled", "replica-soft-anti-affinity": "false"} {
		setting := &longhorn.Setting{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: longhornNamespace}, Value: value}
		Expect(k8sClient.Create(ctx, setting)).To(Succeed())
	}
})

// longhornCRDs writes the CRDs of the Longhorn version the types come from to a
// file. The file in the module is meant for the Helm chart, so lines with
// template expressions, which only add labels, are dropped.
func longhornCRDs() string {
	dir, err := exec.Command("go", "list", "-m", "-f", "{{.Dir}}", "github.com/longhorn/longhorn-manager").Output()
	Expect(err).NotTo(HaveOccurred())
	raw, err := os.ReadFile(filepath.Join(strings.TrimSpace(string(dir)), "k8s", "crds.yaml"))
	Expect(err).NotTo(HaveOccurred())

	lines := slices.DeleteFunc(strings.Split(string(raw), "\n"), func(line string) bool {
		return strings.Contains(line, "{{")
	})
	file := filepath.Join(GinkgoT().TempDir(), "longhorn-crds.yaml")
	Expect(os.WriteFile(file, []byte(strings.Join(lines, "\n")), 0o600)).To(Succeed())
	return file
}

var _ = AfterSuite(func() {
	Expect(testEnv.Stop()).To(Succeed())
})
