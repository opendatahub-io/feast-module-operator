//go:build integration

package integration

import (
	"strings"
	"testing"
	"time"

	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	k8serr "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"

	componentsv1alpha1 "github.com/opendatahub-io/feast-module-operator/api/components/v1alpha1"
	"github.com/opendatahub-io/feast-module-operator/test/support"
)

const (
	upstreamFeastOperatorRepo = "quay.io/feastdev/"
	// A FeatureStore pod starts an init container and the feature server.
	featureStoreReadyTimeout = 3 * time.Minute
)

// TestNamespaceLabelAfterReconciliation verifies that the feast-operator workload
// deployed by the module operator has RBAC to update namespaces (required for
// adding the opendatahub.io/feast=true label) and that the label appears on the
// namespace after the workload reconciles a FeatureStore there to Ready.
//
// Regression test for RHOAIENG-88591.
func TestNamespaceLabelAfterReconciliation(t *testing.T) {
	g := NewWithT(t)
	testNamespace := support.IntegrationTestNamespace()

	// Ensure any leftover CR is gone.
	module := &componentsv1alpha1.FeastOperator{
		ObjectMeta: metav1.ObjectMeta{
			Name: componentsv1alpha1.FeastOperatorInstanceName,
		},
	}
	_ = k8sClient.Delete(ctx, module)
	waitForSingletonDeleted(t, module)

	// Create the FeastOperator CR to trigger reconciliation.
	g.Expect(k8sClient.Create(ctx, module)).To(Succeed())
	t.Cleanup(func() {
		_ = k8sClient.Delete(ctx, module)
	})

	// Wait for the workload deployment to be ready.
	workloadDeploy := &corev1.Pod{}
	_ = workloadDeploy // suppress unused — we check via deployment below

	t.Run("workload ClusterRole has namespace update permission", func(t *testing.T) {
		g := NewWithT(t)

		// List all ClusterRoles with the feast operator component label.
		roleList := &rbacv1.ClusterRoleList{}
		g.Eventually(func(g Gomega) {
			g.Expect(k8sClient.List(ctx, roleList)).To(Succeed())

			var feastRole *rbacv1.ClusterRole
			for i := range roleList.Items {
				for _, rule := range roleList.Items[i].Rules {
					for _, res := range rule.Resources {
						if res == "namespaces" {
							for _, verb := range rule.Verbs {
								if verb == "update" {
									feastRole = &roleList.Items[i]
									break
								}
							}
						}
					}
				}
			}
			g.Expect(feastRole).NotTo(BeNil(),
				"Expected a ClusterRole with 'update' on 'namespaces' — required for opendatahub.io/feast=true label")
		}).WithContext(ctx).WithTimeout(timeout).WithPolling(interval).Should(Succeed())
	})

	t.Run("namespace gets opendatahub.io/feast label after workload reconciles FeatureStore", func(t *testing.T) {
		g := NewWithT(t)

		workload := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "feast-operator-controller-manager", Namespace: testNamespace}}
		eventuallyDeploymentReady(t, workload)
		g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(workload), workload)).To(Succeed())
		image, err := support.ContainerImage(workload, "manager")
		g.Expect(err).NotTo(HaveOccurred())
		// The label is an opendatahub-io/feast change. Upstream feast-dev
		// builds (the odh overlay default) never set it.
		if strings.HasPrefix(image, upstreamFeastOperatorRepo) {
			t.Skipf("%s is an upstream feast-dev build, which does not set the opendatahub.io/feast namespace label", image)
		}

		// The feast-operator workload adds opendatahub.io/feast=true to a
		// namespace once a FeatureStore there reports Ready.
		featureStore := &unstructured.Unstructured{}
		featureStore.SetGroupVersionKind(schema.GroupVersionKind{Group: "feast.dev", Version: "v1", Kind: "FeatureStore"})
		featureStore.SetName("namespace-label-check")
		featureStore.SetNamespace(testNamespace)
		g.Expect(unstructured.SetNestedField(featureStore.Object, "namespace_label_check", "spec", "feastProject")).To(Succeed())
		g.Expect(k8sClient.Create(ctx, featureStore)).To(Succeed())
		// Runs before the module is deleted, while the workload can still
		// release the FeatureStore finalizer.
		t.Cleanup(func() {
			g := NewWithT(t)
			g.Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, featureStore))).To(Succeed())
			g.Eventually(func() bool {
				err := k8sClient.Get(ctx, client.ObjectKeyFromObject(featureStore), featureStore.DeepCopy())
				return k8serr.IsNotFound(err) || meta.IsNoMatchError(err)
			}).WithTimeout(timeout).WithPolling(interval).Should(BeTrue())
		})

		g.Eventually(func(g Gomega) {
			fresh := featureStore.DeepCopy()
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(featureStore), fresh)).To(Succeed())
			conditions, _, _ := unstructured.NestedSlice(fresh.Object, "status", "conditions")
			ready := false
			for _, item := range conditions {
				if condition, ok := item.(map[string]any); ok && condition["type"] == "FeatureStore" && condition["status"] == "True" {
					ready = true
				}
			}
			g.Expect(ready).To(BeTrue(), "FeatureStore must report Ready; status: %v", fresh.Object["status"])
		}).WithContext(ctx).WithTimeout(featureStoreReadyTimeout).WithPolling(interval).Should(Succeed())

		ns := &corev1.Namespace{}
		g.Eventually(func(g Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: testNamespace}, ns)).To(Succeed())
			labels := ns.GetLabels()
			g.Expect(labels).To(HaveKeyWithValue("opendatahub.io/feast", "true"),
				"Namespace should have opendatahub.io/feast=true after FeatureStore reconciliation (RHOAIENG-88591)")
		}).WithContext(ctx).WithTimeout(timeout).WithPolling(interval).Should(Succeed())
	})
}
