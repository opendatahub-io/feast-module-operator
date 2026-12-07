/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package feastoperator

import (
	"context"
	"path/filepath"
	"testing"

	promv1 "github.com/prometheus-operator/prometheus-operator/pkg/apis/monitoring/v1"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	k8serr "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	componentApi "github.com/opendatahub-io/feast-module-operator/api/components/v1alpha1"
	moduleconfig "github.com/opendatahub-io/feast-module-operator/pkg/config"
	fwapi "github.com/opendatahub-io/odh-platform-utilities/framework/api"
	"github.com/opendatahub-io/odh-platform-utilities/framework/controller/conditions"
	odhtypes "github.com/opendatahub-io/opendatahub-operator/v2/pkg/controller/types"
)

const (
	dchTestNamespace = "applications"
	dchTestVersion   = "3.7.0"
)

func newDCHService(namespace string) *unstructured.Unstructured {
	obj := &unstructured.Unstructured{}
	obj.SetGroupVersionKind(dchServiceGVK)
	obj.SetName("default-dataconnectservice")
	obj.SetNamespace(namespace)
	return obj
}

func newDCHTestRequest(t *testing.T, enabled bool) (*Module, *odhtypes.ReconciliationRequest) {
	t.Helper()
	scheme := initCapabilitiesTestScheme()
	require.NoError(t, promv1.AddToScheme(scheme))
	owner := newTestFeastOperator()
	owner.UID = "data-module-uid"
	owner.Generation = 1
	state := componentApi.CapabilityRemoved
	if enabled {
		state = componentApi.CapabilityManaged
	}
	owner.Spec.Capabilities = &componentApi.CapabilitiesSpec{
		DataConnectHub: &componentApi.DataConnectHubCapabilitySpec{
			CapabilitySpec: componentApi.CapabilitySpec{ManagementState: state},
		},
	}
	cli := fake.NewClientBuilder().WithScheme(scheme).
		WithIndex(&corev1.ConfigMap{}, "metadata.name", func(obj client.Object) []string {
			return []string{obj.GetName()}
		}).WithObjects(owner, &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: PlatformConfigCMName, Namespace: dchTestNamespace},
		Data:       map[string]string{PlatformVersionKey: dchTestVersion},
	}).Build()
	aggregator, err := conditions.NewAggregator(fwapi.ConditionTypeReady,
		conditions.Dependent(dchReadyCondition, conditions.HealthyWhenTrue),
		conditions.Dependent("DeploymentsAvailable", conditions.HealthyWhenTrue))
	require.NoError(t, err)
	rr := &odhtypes.ReconciliationRequest{
		Client: cli, Instance: owner, Conditions: conditions.NewManager(owner, aggregator),
	}
	rr.Conditions.MarkTrue("DeploymentsAvailable")
	m := &Module{cfg: &moduleconfig.Config{
		ApplicationsNamespace: dchTestNamespace,
		PlatformType:          "OpenDataHub",
		ManifestsPath:         filepath.Join("..", "..", "..", "config", "manifests"),
	}}
	return m, rr
}

func TestDCHDisabledWithoutInstalledAPI(t *testing.T) {
	m, rr := newDCHTestRequest(t, false)
	m.reader = fake.NewClientBuilder().WithScheme(rr.Client.Scheme()).
		WithIndex(&corev1.ConfigMap{}, "metadata.name", func(obj client.Object) []string {
			return []string{obj.GetName()}
		}).WithInterceptorFuncs(interceptor.Funcs{
		Get: func(ctx context.Context, cli client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if _, ok := obj.(*unstructured.Unstructured); ok {
				return &meta.NoKindMatchError{GroupKind: schema.GroupKind{Group: dchServiceGVK.Group, Kind: dchServiceGVK.Kind}}
			}
			return cli.Get(ctx, key, obj, opts...)
		},
	}).Build()
	require.NoError(t, m.prepareDataConnectHub(context.Background(), rr))
	require.NoError(t, m.renderDataConnectHub(context.Background(), rr))
	require.Empty(t, rr.Resources)
	require.Equal(t, metav1.ConditionTrue, rr.Conditions.GetCondition(dchReadyCondition).Status)
}

func TestDCHConfigurationWithoutApplicationCreation(t *testing.T) {
	m, rr := newDCHTestRequest(t, true)
	capability := rr.Instance.(*componentApi.FeastOperator).Spec.Capabilities.DataConnectHub
	capability.Gateway = &componentApi.DataConnectHubGatewaySpec{Name: "platform-gateway", Namespace: "ingress"}
	capability.TokenReviewAudiences = []string{"https://issuer.example"}
	require.NoError(t, m.prepareDataConnectHub(context.Background(), rr))
	require.Len(t, rr.Resources, 1)
	cm := rr.Resources[0]
	require.Equal(t, "ConfigMap", cm.GetKind())
	require.Equal(t, dchNamespaceODH, cm.GetNamespace())
	data, _, err := unstructured.NestedStringMap(cm.Object, "data")
	require.NoError(t, err)
	require.Equal(t, dchTestVersion, data[PlatformVersionKey])
	require.Equal(t, "platform-gateway", data["gateway.name"])
	require.Equal(t, "ingress", data["gateway.namespace"])
	require.Equal(t, dchTestNamespace, data["gateway.routeNamespace"])
	require.Equal(t, "https://issuer.example", data["auth.tokenReviewAudiences"])
	service := newDCHService(dchNamespaceODH)
	require.True(t, k8serr.IsNotFound(rr.Client.Get(t.Context(), client.ObjectKeyFromObject(service), service)))
}

func TestDCHRefusesUnownedResources(t *testing.T) {
	m, rr := newDCHTestRequest(t, true)
	obj := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: dchConfigName, Namespace: dchNamespaceODH}}
	require.NoError(t, rr.Client.Create(t.Context(), obj))
	require.ErrorContains(t, m.prepareDataConnectHub(t.Context(), rr), "ownership conflict")
	require.Empty(t, rr.Resources)
	require.NoError(t, rr.Client.Get(t.Context(), client.ObjectKeyFromObject(obj), obj))
	require.Empty(t, obj.GetOwnerReferences())
}

func TestDCHAcceptsUserOwnedApplicationWithoutAdoptingIt(t *testing.T) {
	m, rr := newDCHTestRequest(t, true)
	service := newDCHService(dchNamespaceODH)
	service.Object["spec"] = map[string]any{"restService": map[string]any{"replicas": int64(3)}}
	require.NoError(t, rr.Client.Create(t.Context(), service))
	uid := service.GetUID()
	require.NoError(t, m.prepareDataConnectHub(t.Context(), rr))
	require.Len(t, rr.Resources, 1)
	require.Equal(t, "ConfigMap", rr.Resources[0].GetKind())
	require.NoError(t, rr.Client.Get(t.Context(), client.ObjectKeyFromObject(service), service))
	require.Equal(t, uid, service.GetUID())
	require.Empty(t, service.GetOwnerReferences())
	require.Equal(t, int64(3), service.Object["spec"].(map[string]any)["restService"].(map[string]any)["replicas"])
}

func TestDCHCleanupWaitsForApplication(t *testing.T) {
	ctx := context.Background()
	m, rr := newDCHTestRequest(t, false)
	owner := rr.Instance.(*componentApi.FeastOperator)
	service := newDCHService(dchNamespaceODH)
	service.SetFinalizers([]string{"dataconnecthub.opendatahub.io/finalizer"})
	require.NoError(t, controllerutil.SetControllerReference(owner, service, rr.Client.Scheme()))
	require.NoError(t, rr.Client.Create(ctx, service))
	controller := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: dchDeploymentName, Namespace: dchTestNamespace}}
	require.NoError(t, rr.Client.Create(ctx, controller))
	require.NoError(t, controllerutil.SetControllerReference(owner, controller, rr.Client.Scheme()))
	require.NoError(t, rr.Client.Update(ctx, controller))
	config := newDCHCleanupConfig(t, rr)
	role := &rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: "dch-controller-role"}}
	require.NoError(t, rr.Client.Create(ctx, role))

	require.Error(t, m.prepareDataConnectHub(ctx, rr))
	require.ErrorContains(t, m.cleanupClusterResources(ctx, rr), "waiting for DataConnectService cleanup")
	require.NoError(t, rr.Client.Get(ctx, client.ObjectKeyFromObject(controller), controller))
	require.NoError(t, rr.Client.Get(ctx, client.ObjectKeyFromObject(role), role))
	require.NoError(t, rr.Client.Get(ctx, client.ObjectKeyFromObject(service), service))
	require.True(t, service.GetDeletionTimestamp().IsZero(), "cleanup must not delete the application")
	require.NoError(t, rr.Client.Get(ctx, client.ObjectKeyFromObject(config), config))
	require.Equal(t, "Removed", config.Data[dchManagementStateKey])
	require.NotEmpty(t, config.Annotations[dchCleanupRequest])

	// Re-enable while cleanup is running: never recreate/adopt a terminating CR.
	owner.Spec.Capabilities.DataConnectHub.ManagementState = componentApi.CapabilityManaged
	require.NoError(t, m.prepareDataConnectHub(ctx, rr))
	require.Len(t, rr.Resources, 1, "enabling the controller must not recreate the legacy application")
	rr.Resources = nil
	owner.Spec.Capabilities.DataConnectHub.ManagementState = componentApi.CapabilityRemoved
	service.SetFinalizers(nil)
	require.NoError(t, rr.Client.Update(ctx, service))
	acknowledgeDCHCleanup(t, rr, config)
	require.Error(t, m.prepareDataConnectHub(ctx, rr), "foreground controller deletion must finish before config removal")
	require.NoError(t, m.prepareDataConnectHub(ctx, rr))
	require.NoError(t, m.renderDataConnectHub(ctx, rr))
	require.Empty(t, rr.Resources, "DCH controller resources can now be garbage-collected")
}

func TestDCHDisablePreservesStandaloneApplication(t *testing.T) {
	m, rr := newDCHTestRequest(t, false)
	service := newDCHService(dchNamespaceODH)
	service.SetName("user-owned-application")
	service.SetFinalizers([]string{"dataconnecthub.opendatahub.io/finalizer"})
	require.NoError(t, rr.Client.Create(context.Background(), service))
	config := newDCHCleanupConfig(t, rr)
	role := &rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: "dch-controller-role"}}
	require.NoError(t, rr.Client.Create(t.Context(), role))
	require.Error(t, m.prepareDataConnectHub(context.Background(), rr))
	require.ErrorContains(t, m.cleanupClusterResources(context.Background(), rr), "waiting for DataConnectService cleanup")
	require.NoError(t, rr.Client.Get(t.Context(), client.ObjectKeyFromObject(role), role), "controller RBAC must outlive user application cleanup")
	require.NoError(t, rr.Client.Get(context.Background(), client.ObjectKeyFromObject(service), service))
	require.True(t, service.GetDeletionTimestamp().IsZero())
	service.SetFinalizers(nil)
	require.NoError(t, rr.Client.Update(t.Context(), service))
	acknowledgeDCHCleanup(t, rr, config)
	require.NoError(t, m.prepareDataConnectHub(t.Context(), rr))
	require.NoError(t, rr.Client.Get(t.Context(), client.ObjectKeyFromObject(service), service))
	require.True(t, service.GetDeletionTimestamp().IsZero())
}

func newDCHCleanupConfig(t *testing.T, rr *odhtypes.ReconciliationRequest) *corev1.ConfigMap {
	t.Helper()
	cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: dchConfigName, Namespace: dchNamespaceODH}, Data: map[string]string{dchManagementStateKey: "Managed"}}
	require.NoError(t, controllerutil.SetControllerReference(rr.Instance, cm, rr.Client.Scheme()))
	require.NoError(t, rr.Client.Create(t.Context(), cm))
	return cm
}

func acknowledgeDCHCleanup(t *testing.T, rr *odhtypes.ReconciliationRequest, cm *corev1.ConfigMap) {
	t.Helper()
	require.NoError(t, rr.Client.Get(t.Context(), client.ObjectKeyFromObject(cm), cm))
	if cm.Annotations == nil {
		cm.Annotations = map[string]string{}
	}
	cm.Annotations[dchCleanupAcknowledged] = cm.Annotations[dchCleanupRequest]
	controllerutil.RemoveFinalizer(cm, dchCleanupFinalizer)
	require.NoError(t, rr.Client.Update(t.Context(), cm))
}

func setDCHTestImages(t *testing.T) {
	t.Helper()
	for _, name := range dchImageNames {
		t.Setenv(name, "mirror.example/"+name+"@sha256:0123456789abcdef")
	}
}

func TestDCHBundleRendering(t *testing.T) {
	m, rr := newDCHTestRequest(t, true)
	setDCHTestImages(t)
	require.NoError(t, m.prepareDataConnectHub(context.Background(), rr))
	require.NoError(t, m.renderDataConnectHub(context.Background(), rr))
	controllers := 0
	for i := range rr.Resources {
		obj := &rr.Resources[i]
		require.NotEqual(t, "Namespace", obj.GetKind(), "the platform owns the shared namespace")
		require.NotEqual(t, "DataConnectHub", obj.GetKind(), "there must not be another module CR")
		require.NotEqual(t, "DataConnectService", obj.GetKind(), "the module must not create an application")
		if obj.GetKind() == "CustomResourceDefinition" {
			scope, _, err := unstructured.NestedString(obj.Object, "spec", "scope")
			require.NoError(t, err)
			require.Equal(t, "Namespaced", scope)
			require.Empty(t, obj.GetOwnerReferences())
		} else {
			require.True(t, ownedByDataModule(obj, rr.Instance.(*componentApi.FeastOperator)), obj.GetName())
		}
		if obj.GetKind() != "Deployment" {
			continue
		}
		controllers++
		require.Equal(t, dchDeploymentName, obj.GetName())
		require.Equal(t, dchTestNamespace, obj.GetNamespace())
		var deployment appsv1.Deployment
		require.NoError(t, runtime.DefaultUnstructuredConverter.FromUnstructured(obj.Object, &deployment))
		container := deployment.Spec.Template.Spec.Containers[0]
		require.Contains(t, container.Env, corev1.EnvVar{Name: "CONTROLLER_SERVICE_ACCOUNT", Value: deployment.Spec.Template.Spec.ServiceAccountName})
		require.Equal(t, "256Mi", container.Resources.Requests.Memory().String())
		require.Equal(t, "1Gi", container.Resources.Limits.Memory().String())
		require.Contains(t, container.Env, corev1.EnvVar{Name: "GOMEMLIMIT", Value: "768MiB"})
		require.Equal(t, "mirror.example/"+dchImageNames[0]+"@sha256:0123456789abcdef", container.Image)
		for _, name := range dchImageNames[1:] {
			found := false
			for _, env := range container.Env {
				if env.Name == name {
					found = true
					require.Equal(t, "mirror.example/"+name+"@sha256:0123456789abcdef", env.Value)
				}
			}
			require.True(t, found, name)
		}
	}
	require.Equal(t, 1, controllers)
}

func TestDCHBundleInstallsControllerAndUserRoles(t *testing.T) {
	for _, platform := range []string{"OpenDataHub", "OpenShift AI Self-Managed", "XKS"} {
		t.Run(platform, func(t *testing.T) {
			m, rr := newDCHTestRequest(t, true)
			m.cfg.PlatformType = platform
			setDCHTestImages(t)
			roles := map[string]bool{
				"dc-controller-manager-role":               false,
				"dc-controller-dataconnecthub-admin-role":  false,
				"dc-controller-dataconnecthub-editor-role": false,
				"dc-controller-dataconnecthub-viewer-role": false,
			}
			require.NoError(t, m.renderDataConnectHub(t.Context(), rr))
			foundControllerBinding := false
			for i := range rr.Resources {
				obj := &rr.Resources[i]
				if obj.GetKind() == "ClusterRole" {
					if _, expected := roles[obj.GetName()]; expected {
						roles[obj.GetName()] = true
						require.True(t, ownedByDataModule(obj, rr.Instance.(*componentApi.FeastOperator)))
					}
				}
				if obj.GetKind() == "ClusterRoleBinding" {
					roleName, _, err := unstructured.NestedString(obj.Object, "roleRef", "name")
					require.NoError(t, err)
					if obj.GetName() == "dc-controller-manager-rolebinding" {
						foundControllerBinding = true
						require.Equal(t, "dc-controller-manager-role", roleName)
					} else {
						require.NotContains(t, roles, roleName, "DCS helper roles must not be bound to controller service accounts")
					}
				}
			}
			require.True(t, foundControllerBinding)
			for name, found := range roles {
				require.True(t, found, "module must install %s", name)
			}
		})
	}
}

func TestDCHMissingImagesFailsClosed(t *testing.T) {
	m, rr := newDCHTestRequest(t, true)
	for _, name := range dchImageNames {
		t.Setenv(name, "")
	}
	require.ErrorContains(t, m.renderDataConnectHub(context.Background(), rr), dchImageNames[0])
}

func TestDCHInfrastructureNamespaceSelection(t *testing.T) {
	for _, tc := range []struct {
		platform string
		override string
		want     string
	}{
		{"Open Data Hub", "", dchNamespaceODH},
		{"OpenShift AI Self-Managed", "", dchNamespaceRHOAI},
		{"OpenShift AI Cloud Service", "", dchNamespaceRHOAI},
		{"OpenShift AI Self-Managed", "custom-dch-infra", "custom-dch-infra"},
	} {
		t.Run(tc.platform+"/"+tc.override, func(t *testing.T) {
			m, rr := newDCHTestRequest(t, true)
			m.cfg.PlatformType = tc.platform
			owner := rr.Instance.(*componentApi.FeastOperator)
			owner.Spec.Capabilities.DataConnectHub.Namespace = tc.override
			require.NoError(t, m.prepareDataConnectHub(t.Context(), rr))
			for _, obj := range rr.Resources {
				require.Equal(t, tc.want, obj.GetNamespace())
			}
			ns := &corev1.Namespace{}
			require.NoError(t, rr.Client.Get(t.Context(), client.ObjectKey{Name: tc.want}, ns))
			require.Empty(t, ns.OwnerReferences)
		})
	}
}

func TestDCHNamespaceRemovalFindsLegacyApplication(t *testing.T) {
	m, rr := newDCHTestRequest(t, true)
	owner := rr.Instance.(*componentApi.FeastOperator)
	legacy := newDCHService(dchTestNamespace)
	require.NoError(t, controllerutil.SetControllerReference(owner, legacy, rr.Client.Scheme()))
	require.NoError(t, rr.Client.Create(t.Context(), legacy))
	require.NoError(t, m.prepareDataConnectHub(t.Context(), rr))
	require.Len(t, rr.Resources, 1, "legacy applications are not moved or recreated")
	config := newDCHCleanupConfig(t, rr)
	owner.Spec.Capabilities.DataConnectHub.ManagementState = componentApi.CapabilityRemoved
	pending, err := m.deleteDCHService(t.Context(), rr)
	require.NoError(t, err)
	require.True(t, pending)
	require.NoError(t, rr.Client.Get(t.Context(), client.ObjectKeyFromObject(legacy), legacy))
	require.True(t, legacy.GetDeletionTimestamp().IsZero())
	require.NoError(t, rr.Client.Get(t.Context(), client.ObjectKeyFromObject(config), config))
	require.Equal(t, "Removed", config.Data[dchManagementStateKey])
}

func TestDCHBundlePreservesSharedServiceCA(t *testing.T) {
	ctx := context.Background()
	m, rr := newDCHTestRequest(t, true)
	setDCHTestImages(t)
	shared := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name: "openshift-service-ca.crt", Namespace: dchTestNamespace,
			Annotations: map[string]string{"service.beta.openshift.io/inject-cabundle": "true"},
		},
		Data: map[string]string{"service-ca.crt": "existing-shared-ca"},
	}
	require.NoError(t, rr.Client.Create(ctx, shared))
	before := shared.DeepCopy()
	require.NoError(t, m.prepareDataConnectHub(ctx, rr))
	require.NoError(t, m.renderDataConnectHub(ctx, rr))
	foundBundle, foundMount, foundMonitor, foundMetrics := false, false, false, false
	for i := range rr.Resources {
		obj := &rr.Resources[i]
		switch obj.GetKind() {
		case "ConfigMap":
			require.NotEqual(t, shared.Name, obj.GetName(), "never adopt or garbage-collect the shared CA bundle")
			if obj.GetName() == "dc-controller-service-ca" {
				foundBundle = true
				require.Equal(t, "true", obj.GetAnnotations()["service.beta.openshift.io/inject-cabundle"])
				require.True(t, ownedByDataModule(obj, rr.Instance.(*componentApi.FeastOperator)))
			}
		case "Deployment":
			var deployment appsv1.Deployment
			require.NoError(t, runtime.DefaultUnstructuredConverter.FromUnstructured(obj.Object, &deployment))
			for _, volume := range deployment.Spec.Template.Spec.Volumes {
				if volume.Name == "metrics-certs" {
					require.NotNil(t, volume.Secret)
					var keys []string
					for _, item := range volume.Secret.Items {
						keys = append(keys, item.Key)
					}
					require.ElementsMatch(t, []string{"tls.crt", "tls.key"}, keys,
						"OpenShift serving-cert Secrets do not contain ca.crt")
					foundMetrics = true
				}
				if volume.Name == "service-ca" {
					require.NotNil(t, volume.ConfigMap)
					require.Equal(t, "dc-controller-service-ca", volume.ConfigMap.Name)
					foundMount = true
				}
			}
		case "ServiceMonitor":
			var monitor promv1.ServiceMonitor
			require.NoError(t, runtime.DefaultUnstructuredConverter.FromUnstructured(obj.Object, &monitor))
			require.NotEmpty(t, monitor.Spec.Endpoints)
			require.NotNil(t, monitor.Spec.Endpoints[0].TLSConfig)
			require.NotNil(t, monitor.Spec.Endpoints[0].TLSConfig.CA.ConfigMap)
			require.Equal(t, "dc-controller-service-ca", monitor.Spec.Endpoints[0].TLSConfig.CA.ConfigMap.Name)
			foundMonitor = true
		}
	}
	require.True(t, foundBundle)
	require.True(t, foundMount)
	require.True(t, foundMonitor)
	require.True(t, foundMetrics)
	require.NoError(t, rr.Client.Get(ctx, client.ObjectKeyFromObject(shared), shared))
	require.Equal(t, before, shared, "shared CA contents, annotations and ownership must remain untouched")
}

func TestDCHControllerReadinessDoesNotDependOnApplication(t *testing.T) {
	for _, tc := range []struct {
		name, childReady, degraded, version, wantReason       string
		noApplication, stale, controllerPending, feastPending bool
	}{
		{name: "no application", noApplication: true, wantReason: "Ready"},
		{name: "ready", childReady: "True", degraded: "False", version: dchTestVersion, wantReason: "Ready"},
		{name: "database prerequisite", childReady: "False", degraded: "True", version: "3.6.0", wantReason: "Ready"},
		{name: "degraded", childReady: "True", degraded: "True", version: dchTestVersion, wantReason: "Ready"},
		{name: "stale status", childReady: "True", degraded: "False", version: dchTestVersion, stale: true, wantReason: "Ready"},
		{name: "child upgrade pending", childReady: "True", degraded: "False", version: "3.6.0", wantReason: "Ready"},
		{name: "controller rollout", childReady: "True", degraded: "False", version: dchTestVersion, controllerPending: true, wantReason: "ControllerUnavailable"},
		{name: "Feast controller rollout", childReady: "True", degraded: "False", version: dchTestVersion, feastPending: true, wantReason: "Ready"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			m, rr := newDCHTestRequest(t, true)
			owner := rr.Instance.(*componentApi.FeastOperator)
			setPlatformRelease(owner, "3.6.0")
			service := newDCHService(dchNamespaceODH)
			service.SetGeneration(2)
			observed := int64(2)
			if tc.stale {
				observed = 1
			}
			service.Object["status"] = map[string]any{
				"observedGeneration": observed,
				"conditions": []any{
					map[string]any{"type": "Ready", "status": tc.childReady, "reason": "DatabaseSecretMissing", "message": "Application status"},
					map[string]any{"type": "ProvisioningSucceeded", "status": "True"},
					map[string]any{"type": "Degraded", "status": tc.degraded, "reason": "GatewayDegraded", "message": "Gateway status"},
				},
				"releases": []any{
					map[string]any{"name": platformReleaseName, "version": tc.version},
					map[string]any{"name": "rest-service", "version": "1.0"},
				},
			}
			deployment := &appsv1.Deployment{
				ObjectMeta: metav1.ObjectMeta{Name: dchDeploymentName, Namespace: dchTestNamespace, Generation: 1},
				Spec:       appsv1.DeploymentSpec{Replicas: ptr.To(int32(1))},
				Status:     appsv1.DeploymentStatus{ObservedGeneration: 1, ReadyReplicas: 1, UpdatedReplicas: 1},
			}
			if tc.controllerPending {
				deployment.Status.UpdatedReplicas = 0
			}
			require.NoError(t, controllerutil.SetControllerReference(owner, deployment, rr.Client.Scheme()))
			feastDeployment := deployment.DeepCopy()
			feastDeployment.Name = deploymentName
			feastDeployment.Status.UpdatedReplicas = 1
			if tc.feastPending {
				feastDeployment.Status.UpdatedReplicas = 0
			}
			// Preload status; Create on the fake client follows status-subresource semantics.
			objects := []client.Object{owner, deployment, feastDeployment, &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{Name: PlatformConfigCMName, Namespace: dchTestNamespace},
				Data:       map[string]string{PlatformVersionKey: dchTestVersion},
			}}
			if !tc.noApplication {
				require.NoError(t, controllerutil.SetControllerReference(owner, service, rr.Client.Scheme()))
				objects = append(objects, service)
			}
			rr.Client = fake.NewClientBuilder().WithScheme(rr.Client.Scheme()).WithObjects(objects...).Build()
			if tc.name == "degraded" {
				rr.Conditions.MarkTrue(fwapi.ConditionTypeDegraded)
			}
			require.NoError(t, m.reportDataConnectHubStatus(ctx, rr))
			condition := rr.Conditions.GetCondition(dchReadyCondition)
			require.Equal(t, tc.wantReason, condition.Reason)
			if tc.noApplication {
				for _, release := range owner.Status.Releases {
					require.NotContains(t, release.Name, dchReleasePrefix)
				}
			} else if tc.wantReason == "Ready" {
				for _, release := range owner.Status.Releases {
					require.NotContains(t, release.Name, dchReleasePrefix, "application metadata is no longer a module release")
				}
			}
			if tc.name == "degraded" {
				require.Equal(t, metav1.ConditionFalse, rr.Conditions.GetCondition(fwapi.ConditionTypeDegraded).Status)
			}
			require.NoError(t, m.reconcilePlatformVersion(ctx, rr))
			if tc.wantReason == "Ready" && !tc.feastPending {
				require.Equal(t, metav1.ConditionTrue, condition.Status)
				require.Equal(t, dchTestVersion, getPlatformRelease(owner))
			} else if tc.feastPending {
				require.Equal(t, "3.6.0", getPlatformRelease(owner))
				require.Equal(t, metav1.ConditionFalse, rr.Conditions.GetCondition("DeploymentsAvailable").Status)
			} else {
				require.Equal(t, metav1.ConditionFalse, condition.Status)
				require.Equal(t, "3.6.0", getPlatformRelease(owner))
			}
			owner.Spec.Capabilities.DataConnectHub.ManagementState = componentApi.CapabilityRemoved
			require.NoError(t, m.reportDataConnectHubStatus(ctx, rr))
			for _, release := range owner.Status.Releases {
				require.NotContains(t, release.Name, dchReleasePrefix)
			}
		})
	}
}

func TestDCHModuleReadyDoesNotFlipWhenApplicationLosesDatabase(t *testing.T) {
	m, rr := newDCHTestRequest(t, true)
	owner := rr.Instance.(*componentApi.FeastOperator)
	controller := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: dchDeploymentName, Namespace: dchTestNamespace, Generation: 1},
		Spec:       appsv1.DeploymentSpec{Replicas: ptr.To(int32(1))},
		Status:     appsv1.DeploymentStatus{ObservedGeneration: 1, UpdatedReplicas: 1, ReadyReplicas: 1},
	}
	require.NoError(t, controllerutil.SetControllerReference(owner, controller, rr.Client.Scheme()))
	feast := controller.DeepCopy()
	feast.Name = deploymentName
	application := newDCHService(dchNamespaceODH)
	application.Object["status"] = map[string]any{
		"conditions": []any{map[string]any{"type": "Ready", "status": "True"}},
	}
	rr.Client = fake.NewClientBuilder().WithScheme(rr.Client.Scheme()).WithObjects(
		owner, controller, feast, application, &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Name: PlatformConfigCMName, Namespace: dchTestNamespace},
			Data:       map[string]string{PlatformVersionKey: dchTestVersion},
		},
	).Build()

	ctx := t.Context()
	require.NoError(t, m.reportDataConnectHubStatus(ctx, rr))
	require.True(t, rr.Conditions.IsHappy(), "module Ready must reflect operator rollout")
	require.NoError(t, m.reconcilePlatformVersion(ctx, rr))
	require.Equal(t, dchTestVersion, getPlatformRelease(owner))

	require.NoError(t, rr.Client.Get(ctx, client.ObjectKeyFromObject(application), application))
	application.Object["status"] = map[string]any{
		"conditions": []any{
			map[string]any{"type": "Ready", "status": "False", "reason": "DatabaseSecretMissing"},
			map[string]any{"type": "ProvisioningSucceeded", "status": "False", "reason": "DatabaseSecretMissing"},
			map[string]any{"type": "Degraded", "status": "True", "reason": "DatabaseSecretMissing"},
		},
	}
	require.NoError(t, rr.Client.Update(ctx, application))
	require.NoError(t, rr.Client.Get(ctx, client.ObjectKeyFromObject(application), application))
	childConditions, found, err := unstructured.NestedSlice(application.Object, "status", "conditions")
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, "False", childConditions[0].(map[string]any)["status"])
	require.NoError(t, m.reportDataConnectHubStatus(ctx, rr))
	require.True(t, rr.Conditions.IsHappy(), "unready application must not flip module Ready")
	require.Equal(t, metav1.ConditionTrue, rr.Conditions.GetCondition(dchReadyCondition).Status)
	require.Equal(t, metav1.ConditionTrue, rr.Conditions.GetCondition(fwapi.ConditionTypeReady).Status)
	require.Equal(t, metav1.ConditionFalse, rr.Conditions.GetCondition(fwapi.ConditionTypeDegraded).Status)
	require.NoError(t, m.reconcilePlatformVersion(ctx, rr))
	require.Equal(t, dchTestVersion, getPlatformRelease(owner))
}
