//go:build integration

package integration

import (
	"testing"
	"time"

	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	k8serr "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	componentsv1alpha1 "github.com/opendatahub-io/feast-module-operator/api/components/v1alpha1"
	"github.com/opendatahub-io/feast-module-operator/test/support"
)

const dchLifecycleCapabilityLabel = "data.opendatahub.io/capability"

// testDataConnectHubRemoval exercises the running module controller and its
// real GC against the integration cluster. The test models the DCH cleanup
// acknowledgment while preserving a user-owned application;
// no database or live DCH service is needed for the lifecycle contract.
func (ct *capabilityTests) testDataConnectHubRemoval(t *testing.T) {
	g := NewWithT(t)
	const (
		holdFinalizer       = "test.opendatahub.io/dch-cleanup-hold"
		gatewayName         = "dch-lifecycle-gateway"
		audience            = "https://dch-lifecycle.example"
		cleanupFinalizer    = "dataconnecthub.opendatahub.io/capability-cleanup"
		cleanupRequest      = "dataconnecthub.opendatahub.io/cleanup-request"
		cleanupAcknowledged = "dataconnecthub.opendatahub.io/cleanup-acknowledged"
	)
	// Keep dc-controller inert so this test controls the simulated application
	// cleanup. Workload readiness and DCH's own finalizer have separate tests.
	for _, name := range []string{
		"RELATED_IMAGE_ODH_DATA_CONNECT_HUB_CONTROLLER_IMAGE",
		"RELATED_IMAGE_ODH_DATA_CONNECT_HUB_REST_IMAGE",
		"RELATED_IMAGE_ODH_DATA_CONNECT_HUB_FLIGHT_IMAGE",
		"RELATED_IMAGE_ODH_KUBE_RBAC_PROXY_IMAGE",
	} {
		t.Setenv(name, "example.invalid/dch-lifecycle:unused")
	}

	g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(ct.module), ct.module)).To(Succeed())
	g.Expect(ct.module.Spec.DataConnectHubEnabled()).To(BeFalse(), "this test starts with DCH disabled")
	savedCapabilities := ct.module.DeepCopy().Spec.Capabilities
	moduleUID := ct.module.UID
	g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(ct.workloadDeploy), ct.workloadDeploy)).To(Succeed())
	feastUID := ct.workloadDeploy.UID
	feastImage := ct.workloadDeploy.Spec.Template.Spec.Containers[0].Image

	namespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "dch-lifecycle-"}}
	g.Expect(k8sClient.Create(ctx, namespace)).To(Succeed())
	config := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "opendatahub-dataconnecthub-config", Namespace: namespace.Name}}
	application := &unstructured.Unstructured{}
	application.SetGroupVersionKind(schema.GroupVersionKind{
		Group: "dataconnecthub.opendatahub.io", Version: "v1alpha1", Kind: "DataConnectService",
	})
	application.SetName("default-dataconnectservice")
	application.SetNamespace(namespace.Name)
	application.SetFinalizers([]string{holdFinalizer})
	var heldUID types.UID
	// Release only our own finalizer before restoring the capability. Run this
	// even on failure, so test cleanup cannot strand the shared Data module.
	t.Cleanup(func() {
		if heldUID != "" {
			g.Expect(support.ReleaseFinalizer(ctx, k8sClient, application, heldUID, holdFinalizer)).To(Succeed())
			g.Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, application, &client.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &heldUID}}))).To(Succeed())
		}
		g.Expect(retry.RetryOnConflict(retry.DefaultRetry, func() error {
			fresh := &componentsv1alpha1.FeastOperator{}
			if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(ct.module), fresh); err != nil {
				return client.IgnoreNotFound(err)
			}
			fresh.Spec.Capabilities = savedCapabilities
			return k8sClient.Update(ctx, fresh)
		})).To(Succeed())
		// The controller is deliberately inert in this module-only test. On
		// failure, complete only the simulated handshake this test owns so the
		// shared module is not stranded with the restored Removed capability.
		g.Eventually(func() bool {
			fresh := &corev1.ConfigMap{}
			if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(config), fresh); err != nil {
				return k8serr.IsNotFound(err)
			}
			if fresh.Data["capability.managementState"] != "Removed" || fresh.Annotations[cleanupRequest] == "" {
				return false
			}
			fresh.Annotations[cleanupAcknowledged] = fresh.Annotations[cleanupRequest]
			controllerutil.RemoveFinalizer(fresh, cleanupFinalizer)
			_ = k8sClient.Update(ctx, fresh)
			return false
		}).WithTimeout(timeout).WithPolling(interval).Should(BeTrue())
		g.Eventually(func() bool {
			err := k8sClient.Get(ctx, client.ObjectKeyFromObject(application), application.DeepCopy())
			return k8serr.IsNotFound(err) || meta.IsNoMatchError(err)
		}).WithTimeout(timeout).WithPolling(interval).Should(BeTrue())
		g.Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, namespace))).To(Succeed())
	})
	// Administrator-owned data must survive capability removal.
	databaseConfig := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "dch-database-config", Namespace: namespace.Name},
		Data:       map[string][]byte{"secret-config.toml": []byte("test-database-configuration")},
	}
	g.Expect(k8sClient.Create(ctx, databaseConfig)).To(Succeed())
	databaseUID := databaseConfig.UID

	g.Expect(retry.RetryOnConflict(retry.DefaultRetry, func() error {
		if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(ct.module), ct.module); err != nil {
			return err
		}
		if ct.module.Spec.Capabilities == nil {
			ct.module.Spec.Capabilities = &componentsv1alpha1.CapabilitiesSpec{
				DataRegistry: componentsv1alpha1.CapabilitySpec{ManagementState: componentsv1alpha1.CapabilityManaged},
			}
		}
		ct.module.Spec.Capabilities.FeatureStore = componentsv1alpha1.CapabilitySpec{ManagementState: componentsv1alpha1.CapabilityRemoved}
		ct.module.Spec.Capabilities.DataRegistry = componentsv1alpha1.CapabilitySpec{ManagementState: componentsv1alpha1.CapabilityRemoved}
		ct.module.Spec.Capabilities.DataConnectHub = &componentsv1alpha1.DataConnectHubCapabilitySpec{
			CapabilitySpec: componentsv1alpha1.CapabilitySpec{ManagementState: componentsv1alpha1.CapabilityManaged},
			Namespace:      namespace.Name,
			Gateway: &componentsv1alpha1.DataConnectHubGatewaySpec{
				Name: gatewayName, Namespace: support.IntegrationTestNamespace(),
			},
			TokenReviewAudiences: []string{audience},
		}
		return k8sClient.Update(ctx, ct.module)
	})).To(Succeed())
	t.Run("DCH-only capability still reconciles the Feast workload", func(t *testing.T) {
		g := NewWithT(t)
		g.Eventually(func(g Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(ct.module), ct.module)).To(Succeed())
			// The cached read can still return the pre-update module, whose
			// capabilities are nil. Retry instead of dereferencing nil.
			g.Expect(ct.module.Spec.Capabilities).NotTo(BeNil())
			g.Expect(ct.module.Spec.Capabilities.FeatureStore.ManagementState).To(Equal(componentsv1alpha1.CapabilityRemoved))
			g.Expect(ct.module.Spec.Capabilities.DataRegistry.ManagementState).To(Equal(componentsv1alpha1.CapabilityRemoved))
			g.Expect(ct.module.Spec.DataConnectHubEnabled()).To(BeTrue())
			// status.observedGeneration advances only when the module is Ready,
			// and the example.invalid DCH images keep DataConnectHubReady False
			// by design. ProvisioningSucceeded records every completed reconcile.
			provisioned := false
			for _, condition := range ct.module.Status.Conditions {
				if condition.Type == "ProvisioningSucceeded" {
					g.Expect(condition.Status).To(Equal(metav1.ConditionTrue))
					g.Expect(condition.ObservedGeneration).To(Equal(ct.module.Generation))
					provisioned = true
				}
			}
			g.Expect(provisioned).To(BeTrue(), "the module must report ProvisioningSucceeded")
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(ct.workloadDeploy), ct.workloadDeploy)).To(Succeed())
			g.Expect(ct.workloadDeploy.UID).To(Equal(feastUID), "the existing Feast operator must be preserved")
			g.Expect(ct.workloadDeploy.Spec.Template.Spec.Containers[0].Image).To(Equal(feastImage), "the running reconciler must repair Feast workload drift")
			owner := metav1.GetControllerOf(ct.workloadDeploy)
			g.Expect(owner).NotTo(BeNil())
			g.Expect(owner.UID).To(Equal(moduleUID))
			capabilities := &corev1.ConfigMap{}
			g.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: capabilitiesConfigMapName, Namespace: support.IntegrationTestNamespace()}, capabilities)).To(Succeed())
			g.Expect(capabilities.Data).To(HaveKeyWithValue("featureStoreEnabled", "false"))
			g.Expect(capabilities.Data).To(HaveKeyWithValue("dataRegistryEnabled", "false"))
			controller := &appsv1.Deployment{}
			g.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: "dc-controller-manager", Namespace: support.IntegrationTestNamespace()}, controller)).To(Succeed())
			controllerOwner := metav1.GetControllerOf(controller)
			g.Expect(controllerOwner).NotTo(BeNil())
			g.Expect(controllerOwner.UID).To(Equal(moduleUID))
		}).WithTimeout(timeout).WithPolling(interval).Should(Succeed())
		// Drift only after the DCH-only generation has been reconciled. Repair
		// under the previous mixed-capability state must not satisfy this test.
		g.Expect(retry.RetryOnConflict(retry.DefaultRetry, func() error {
			if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(ct.workloadDeploy), ct.workloadDeploy); err != nil {
				return err
			}
			ct.workloadDeploy.Spec.Template.Spec.Containers[0].Image = "example.invalid/feast:must-be-reconciled"
			return k8sClient.Update(ctx, ct.workloadDeploy)
		})).To(Succeed())
		g.Eventually(func(g Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(ct.module), ct.module)).To(Succeed())
			g.Expect(ct.module.Spec.Capabilities.FeatureStore.ManagementState).To(Equal(componentsv1alpha1.CapabilityRemoved))
			g.Expect(ct.module.Spec.Capabilities.DataRegistry.ManagementState).To(Equal(componentsv1alpha1.CapabilityRemoved))
			g.Expect(ct.module.Spec.DataConnectHubEnabled()).To(BeTrue())
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(ct.workloadDeploy), ct.workloadDeploy)).To(Succeed())
			g.Expect(ct.workloadDeploy.UID).To(Equal(feastUID))
			g.Expect(ct.workloadDeploy.Spec.Template.Spec.Containers[0].Image).To(Equal(feastImage), "the running reconciler must repair Feast workload drift")
		}).WithTimeout(timeout).WithPolling(interval).Should(Succeed())
	})
	g.Eventually(func(g Gomega) {
		g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(config), config)).To(Succeed())
		g.Expect(config.Data).To(HaveKeyWithValue("gateway.name", gatewayName))
		g.Expect(config.Data).To(HaveKeyWithValue("gateway.namespace", support.IntegrationTestNamespace()))
		g.Expect(config.Data).To(HaveKeyWithValue("gateway.routeNamespace", support.IntegrationTestNamespace()))
		g.Expect(config.Data).To(HaveKeyWithValue("auth.tokenReviewAudiences", audience))
	}).WithTimeout(timeout).WithPolling(interval).Should(Succeed())
	g.Consistently(func() bool {
		err := k8sClient.Get(ctx, client.ObjectKeyFromObject(application), application.DeepCopy())
		return k8serr.IsNotFound(err)
	}).WithTimeout(10*time.Second).WithPolling(interval).Should(BeTrue(), "the module must not create an application")
	// Preserve the existing removal test's mixed-capability baseline below.
	g.Expect(retry.RetryOnConflict(retry.DefaultRetry, func() error {
		if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(ct.module), ct.module); err != nil {
			return err
		}
		ct.module.Spec.Capabilities.FeatureStore.ManagementState = componentsv1alpha1.CapabilityManaged
		ct.module.Spec.Capabilities.DataRegistry.ManagementState = componentsv1alpha1.CapabilityManaged
		return k8sClient.Update(ctx, ct.module)
	})).To(Succeed())
	// A user-owned application must survive capability removal with its spec,
	// UID, and unrelated finalizers intact.
	application.Object["spec"] = map[string]any{"restService": map[string]any{"replicas": int64(2)}}
	g.Expect(k8sClient.Create(ctx, application)).To(Succeed())
	heldUID = application.GetUID()
	owner := metav1.GetControllerOf(application)
	g.Expect(owner).To(BeNil())
	g.Expect(application.GetFinalizers()).To(ContainElement(holdFinalizer))
	g.Expect(retry.RetryOnConflict(retry.DefaultRetry, func() error {
		if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(config), config); err != nil {
			return err
		}
		controllerutil.AddFinalizer(config, cleanupFinalizer)
		return k8sClient.Update(ctx, config)
	})).To(Succeed())
	var installed []client.Object
	g.Eventually(func(g Gomega) {
		installed = nil
		for _, list := range dchLifecycleResourceLists() {
			g.Expect(k8sClient.List(ctx, list, client.MatchingLabels{dchLifecycleCapabilityLabel: "dataConnectHub"})).To(Succeed())
			items, err := meta.ExtractList(list)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(items).NotTo(BeEmpty(), "DCH controller bundle should contain %T", list)
			for _, item := range items {
				obj := item.(client.Object)
				g.Expect(obj.GetLabels()).To(HaveKeyWithValue(labelPartOf, "feastoperator"), "deploy must inject the GC selector label")
				g.Expect(metav1.GetControllerOf(obj)).NotTo(BeNil())
				g.Expect(metav1.GetControllerOf(obj).UID).To(Equal(moduleUID))
				installed = append(installed, obj)
			}
		}
	}).WithTimeout(timeout).WithPolling(interval).Should(Succeed())

	g.Expect(retry.RetryOnConflict(retry.DefaultRetry, func() error {
		if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(ct.module), ct.module); err != nil {
			return err
		}
		ct.module.Spec.Capabilities.DataConnectHub.ManagementState = componentsv1alpha1.CapabilityRemoved
		return k8sClient.Update(ctx, ct.module)
	})).To(Succeed())
	g.Eventually(func(g Gomega) {
		g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(application), application)).To(Succeed())
		g.Expect(application.GetDeletionTimestamp()).To(BeNil())
		g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(config), config)).To(Succeed())
		g.Expect(config.Data).To(HaveKeyWithValue("capability.managementState", "Removed"))
		g.Expect(config.Annotations[cleanupRequest]).NotTo(BeEmpty())
	}).WithTimeout(timeout).WithPolling(interval).Should(Succeed())
	g.Consistently(func(g Gomega) {
		for _, obj := range installed {
			fresh := obj.DeepCopyObject().(client.Object)
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(obj), fresh)).To(Succeed())
			g.Expect(fresh.GetUID()).To(Equal(obj.GetUID()))
			g.Expect(fresh.GetDeletionTimestamp()).To(BeNil())
		}
	}).WithTimeout(10 * time.Second).WithPolling(interval).Should(Succeed())
	// Simulate dc-controller completing explicit operand cleanup. This tests
	// module ordering and GC, not dc-controller's cleanup implementation.
	g.Expect(retry.RetryOnConflict(retry.DefaultRetry, func() error {
		if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(config), config); err != nil {
			return err
		}
		config.Annotations[cleanupAcknowledged] = config.Annotations[cleanupRequest]
		controllerutil.RemoveFinalizer(config, cleanupFinalizer)
		return k8sClient.Update(ctx, config)
	})).To(Succeed())
	// Check actual cluster state after GC, not just an empty render result.
	g.Eventually(func(g Gomega) {
		for _, list := range dchLifecycleResourceLists() {
			g.Expect(k8sClient.List(ctx, list, client.MatchingLabels{dchLifecycleCapabilityLabel: "dataConnectHub"})).To(Succeed())
			items, err := meta.ExtractList(list)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(items).To(BeEmpty(), "DCH controller resources must be collected: %T", list)
		}
	}).WithTimeout(timeout).WithPolling(interval).Should(Succeed())
	waitForDeleted(t, config)
	g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(application), application)).To(Succeed())
	g.Expect(application.GetUID()).To(Equal(heldUID))
	g.Expect(application.GetDeletionTimestamp()).To(BeNil())
	g.Expect(application.GetFinalizers()).To(ContainElement(holdFinalizer))
	replicas, _, err := unstructured.NestedInt64(application.Object, "spec", "restService", "replicas")
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(replicas).To(Equal(int64(2)))
	g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(ct.module), ct.module)).To(Succeed())
	g.Expect(ct.module.UID).To(Equal(moduleUID))
	g.Expect(ct.module.Spec.Capabilities.FeatureStore.ManagementState).To(Equal(componentsv1alpha1.CapabilityManaged))
	g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(ct.workloadDeploy), ct.workloadDeploy)).To(Succeed())
	g.Expect(ct.workloadDeploy.UID).To(Equal(feastUID))
	eventuallyDeploymentReady(t, ct.workloadDeploy)
	g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(namespace), namespace)).To(Succeed())
	g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(databaseConfig), databaseConfig)).To(Succeed())
	g.Expect(databaseConfig.UID).To(Equal(databaseUID))
	g.Expect(databaseConfig.Data["secret-config.toml"]).To(Equal([]byte("test-database-configuration")))
	// Capability removal collects controller resources, but not shared API
	// definitions needed by another installation or a later re-enable.
	for _, name := range []string{
		"dataconnectservices.dataconnecthub.opendatahub.io",
		"initdataconnections.dataconnecthub.opendatahub.io",
		"initdataconnectiontypes.dataconnecthub.opendatahub.io",
	} {
		crd := &apiextensionsv1.CustomResourceDefinition{}
		g.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name}, crd)).To(Succeed())
	}
}

func dchLifecycleResourceLists() []client.ObjectList {
	return []client.ObjectList{
		&appsv1.DeploymentList{},
		&corev1.ServiceAccountList{},
		&rbacv1.RoleList{},
		&rbacv1.RoleBindingList{},
		&rbacv1.ClusterRoleList{},
		&rbacv1.ClusterRoleBindingList{},
	}
}
