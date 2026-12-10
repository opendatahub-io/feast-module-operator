//go:build e2e

package e2e

import (
	"fmt"
	"io"
	"os"
	"testing"
	"time"

	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	k8serr "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/lburgazzoli/gomega-matchers/pkg/matchers/jq"

	componentsv1alpha1 "github.com/opendatahub-io/feast-module-operator/api/components/v1alpha1"
	feastoperatorcontroller "github.com/opendatahub-io/feast-module-operator/internal/controller/feastoperator"
	moduleconfig "github.com/opendatahub-io/feast-module-operator/pkg/config"
	"github.com/opendatahub-io/feast-module-operator/test/support"
	"github.com/opendatahub-io/opendatahub-operator/v2/api/common"
)

// e2ePlatformVersion is the platform version published through the platform
// config ConfigMap to emulate the ODH platform operator in the release status
// handshake.
const e2ePlatformVersion = "2.22.0"

type foundationTests struct {
	*feastE2ETest
	moduleCRD       *apiextensionsv1.CustomResourceDefinition
	operatorDeploy  *appsv1.Deployment
	operatorCfgMap  *corev1.ConfigMap
	workloadDeploy  *appsv1.Deployment
	workloadService *corev1.Service
	failedLeaves    []string
}

func newFoundationTests(suite *feastE2ETest) *foundationTests {
	return &foundationTests{
		feastE2ETest: suite,
		moduleCRD: &apiextensionsv1.CustomResourceDefinition{
			ObjectMeta: metav1.ObjectMeta{Name: moduleCRDName},
		},
		operatorDeploy: &appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{
				Name:      operatorDeployName,
				Namespace: suite.operatorNamespace,
			},
		},
		operatorCfgMap: &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{
				Name:      feastoperatorcontroller.PlatformConfigCMName,
				Namespace: suite.operatorNamespace,
			},
		},
		workloadDeploy: &appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{
				Name:      workloadDeployName,
				Namespace: suite.operatorNamespace,
			},
		},
		workloadService: &corev1.Service{
			ObjectMeta: metav1.ObjectMeta{
				Name:      workloadMetricsServiceName,
				Namespace: suite.operatorNamespace,
			},
		},
	}
}

func (ft *foundationTests) Execute(t *testing.T) {
	tests := []struct {
		name string
		run  func(*testing.T)
	}{
		{"should have module CRD installed", ft.testModuleCRDInstalled},
		{"should have operator ConfigMap deployed", ft.testOperatorConfigMap},
		{"should run the operator image built for this PR", ft.testOperatorImage},
		{"should deploy the manifests matching the platform type", ft.testPlatformManifests},
		{"should reject a non-singleton FeastOperator", ft.testSingletonEnforced},
		{"should become ready", ft.testBecomesReady},
		{"should have operator and operand Deployments available", ft.testDeploymentsAvailable},
		{"should report release version and platform", ft.testReleaseStatus},
		{"should set platform labels and annotations", ft.testPlatformLabels},
		{"should set owner references", ft.testOwnerReferences},
		{"should expose a reachable operand Service", ft.testOperandServiceReachable},
		{"should reflect spec changes in operands", ft.testSpecProjectedToOperand},
		{"should report not ready when a critical operand fails", ft.testReadyFalseOnOperandFailure},
		{"should remove operands when the module CR is deleted", ft.testCleanupRemovesOperands},
	}
	for _, test := range tests {
		if !t.Run(test.name, test.run) {
			ft.failedLeaves = append(ft.failedLeaves, t.Name()+"/"+test.name)
		}
	}
}

func (ft *foundationTests) testModuleCRDInstalled(t *testing.T) {
	g := NewWithT(t)

	g.Eventually(k.Get(ft.moduleCRD)).WithContext(ctx).WithTimeout(timeout).WithPolling(interval).Should(
		jq.Match(`.metadata.name == "%s"`, moduleCRDName),
	)
}

func (ft *foundationTests) testOperatorConfigMap(t *testing.T) {
	g := NewWithT(t)

	// The chart deploys the operator config ConfigMap under the well-known
	// platform name (odh-data-config) so the platform operator can merge
	// its managed keys into it. A fresh chart install leaves platformVersion
	// unset. On a live OpenShift AI cluster Platform or PlatformModule owns
	// the ConfigMap and publishes the key; that value is platform-managed.
	g.Eventually(k.Get(ft.operatorCfgMap)).WithContext(ctx).WithTimeout(timeout).WithPolling(interval).Should(And(
		jq.Match(`.metadata.name == "%s"`, feastoperatorcontroller.PlatformConfigCMName),
		jq.Match(`(.data."%s" == null) or ((.metadata.ownerReferences // []) | map(select(.kind == "Platform" or .kind == "PlatformModule")) | length > 0)`, moduleconfig.KeyPlatformVersion),
	))
}

func (ft *foundationTests) testOperatorImage(t *testing.T) {
	expectedImage := os.Getenv("E2E_EXPECTED_IMAGE")
	if expectedImage == "" {
		t.Skip("E2E_EXPECTED_IMAGE is unset; the caller does not assert a specific operator image")
	}
	g := NewWithT(t)

	g.Eventually(func(g Gomega) {
		deploy := &appsv1.Deployment{}
		g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(ft.operatorDeploy), deploy)).To(Succeed())
		g.Expect(support.VerifyContainerImage(deploy, "manager", expectedImage)).To(Succeed())
	}).WithContext(ctx).WithTimeout(timeout).WithPolling(interval).Should(Succeed())
}

// testPlatformManifests validates the platform type chain end to end: the
// env var injected on the operator Deployment (e.g. via the chart's extraEnvs
// knob) is loaded by the operator and drives both the release recorded in
// the platform annotations and the set of manifests it deploys. When no env
// var is injected, the config default applies.
func (ft *foundationTests) testPlatformManifests(t *testing.T) {
	g := NewWithT(t)

	deploy := ft.operatorDeploy.DeepCopy()
	g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(deploy), deploy)).To(Succeed())

	platformType := envVarValue(deploy, platformTypeEnvVar)
	if platformType == "" {
		platformType = moduleconfig.DefaultPlatformType
	}

	// The release recorded on the workload matches the injected platform type.
	g.Eventually(k.Get(ft.workloadDeploy)).WithContext(ctx).WithTimeout(timeout).WithPolling(interval).Should(
		jq.Match(`.metadata.annotations."%s" == "%s"`, annotationType, platformType),
	)

	// RELATED_IMAGE_CRON_JOB is not part of the operator's image param map,
	// so the value on the deployed workload is exactly the one bundled in
	// the selected overlay's params.env.
	expected := support.OverlayParam(t, feastoperatorcontroller.OverlayFor(platformType), "RELATED_IMAGE_CRON_JOB")

	g.Eventually(k.Get(ft.workloadDeploy)).WithContext(ctx).WithTimeout(timeout).WithPolling(interval).Should(
		jq.Match(`.spec.template.spec.containers[] | select(.name == "manager") | .env[] | select(.name == "RELATED_IMAGE_CRON_JOB") | .value == "%s"`, expected),
	)
}

// envVarValue returns the value of the named env var across all containers
// of the deployment's pod template, or "" when not set.
func envVarValue(deploy *appsv1.Deployment, name string) string {
	for _, c := range deploy.Spec.Template.Spec.Containers {
		for _, env := range c.Env {
			if env.Name == name {
				return env.Value
			}
		}
	}
	return ""
}

func (ft *foundationTests) testBecomesReady(t *testing.T) {
	g := NewWithT(t)

	g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(ft.module), ft.module)).To(Succeed())

	g.Eventually(k.Get(ft.module)).WithContext(ctx).WithTimeout(timeout).WithPolling(interval).Should(And(
		jq.Match(`.status.phase == "Ready"`),
		jq.Match(`.status.observedGeneration == .metadata.generation`),
		jq.Match(`.status.conditions[] | select(.type == "Ready") | .status == "True"`),
		jq.Match(`.status.conditions[] | select(.type == "ProvisioningSucceeded") | .status == "True"`),
		jq.Match(`.status.conditions[] | select(.type == "DeploymentsAvailable") | .status == "True"`),
	))

	eventuallyDeploymentReady(t, ft.workloadDeploy)
}

func (ft *foundationTests) dumpFailureEvidence(t *testing.T) {
	t.Helper()

	var out io.Writer = os.Stderr
	evidencePath := os.Getenv("E2E_FAILURE_EVIDENCE")
	if evidencePath != "" {
		evidence, err := os.Create(evidencePath)
		if err != nil {
			t.Logf("failed to create E2E failure evidence file %s: %v", evidencePath, err)
		} else {
			defer func() {
				if err := evidence.Close(); err != nil {
					t.Logf("failed to close E2E failure evidence file %s: %v", evidencePath, err)
				}
			}()
			out = io.MultiWriter(os.Stderr, evidence)
		}
	}

	writeEvidence := func(format string, args ...any) {
		if _, err := fmt.Fprintf(out, format, args...); err != nil {
			t.Logf("failed to write E2E failure evidence: %v", err)
		}
	}

	writeEvidence("=== e2e failure evidence ===\n")
	writeEvidence("platform=%s\n", os.Getenv("ODH_PLATFORM_TYPE"))
	for _, leaf := range ft.failedLeaves {
		writeEvidence("failed leaf: %s\n", leaf)
	}

	deploy := &appsv1.Deployment{}
	if err := k8sClient.Get(ctx, client.ObjectKey{
		Name:      workloadDeployName,
		Namespace: ft.operatorNamespace,
	}, deploy); err != nil {
		writeEvidence("failed to read operand deployment %s: %v\n", workloadDeployName, err)
	} else {
		writeEvidence("operand deployment %s\n", deploy.Name)
		for _, container := range deploy.Spec.Template.Spec.Containers {
			writeEvidence("operand deployment container %s image=%s args=%q\n", container.Name, container.Image, container.Args)
		}
	}

	pods, err := kubeClient.CoreV1().Pods(ft.operatorNamespace).List(ctx, metav1.ListOptions{
		LabelSelector: "control-plane=controller-manager",
	})
	if err != nil {
		writeEvidence("failed to list operand pods: %v\n", err)
		return
	}

	tail := int64(200)
	const maxLogBytes int64 = 64 << 10
	for i := range pods.Items {
		pod := &pods.Items[i]
		writeEvidence("pod %s phase=%s reason=%s\n", pod.Name, pod.Status.Phase, pod.Status.Reason)
		for _, container := range pod.Spec.Containers {
			for _, previous := range []bool{false, true} {
				logType := "current"
				if previous {
					logType = "previous"
				}
				request := kubeClient.CoreV1().Pods(ft.operatorNamespace).GetLogs(pod.Name, &corev1.PodLogOptions{
					Container: container.Name,
					Previous:  previous,
					TailLines: &tail,
				})
				stream, logErr := request.Stream(ctx)
				if logErr != nil {
					writeEvidence("--- pod %s/%s %s logs unavailable: %v ---\n", pod.Name, container.Name, logType, logErr)
					continue
				}
				writeEvidence("--- pod %s/%s %s logs (max %d bytes) ---\n", pod.Name, container.Name, logType, maxLogBytes)
				written, copyErr := io.Copy(out, io.LimitReader(stream, maxLogBytes))
				closeErr := stream.Close()
				writeEvidence("\n")
				if copyErr != nil {
					writeEvidence("--- pod %s/%s %s logs read failed: %v ---\n", pod.Name, container.Name, logType, copyErr)
				}
				if closeErr != nil {
					writeEvidence("--- pod %s/%s %s logs close failed: %v ---\n", pod.Name, container.Name, logType, closeErr)
				}
				if written == maxLogBytes {
					writeEvidence("--- pod %s/%s %s logs truncated at %d bytes ---\n", pod.Name, container.Name, logType, maxLogBytes)
				}
			}
		}
	}
}

func (ft *foundationTests) testDeploymentsAvailable(t *testing.T) {
	g := NewWithT(t)

	g.Eventually(k.Get(ft.operatorDeploy)).WithContext(ctx).WithTimeout(timeout).WithPolling(interval).Should(And(
		jq.Match(`.metadata.namespace == "%s"`, ft.operatorNamespace),
		jq.Match(`.status.readyReplicas >= 1`),
		jq.Match(`.metadata.labels."%s" == "%s"`, labelAppName, operatorDeployName),
	))

	g.Eventually(k.Get(ft.workloadDeploy)).WithContext(ctx).WithTimeout(timeout).WithPolling(interval).Should(And(
		jq.Match(`.metadata.namespace == "%s"`, ft.operatorNamespace),
		jq.Match(`.status.readyReplicas >= 1`),
		jq.Match(`.metadata.labels."%s" == "true"`, odhComponentLabel),
		jq.Match(`.metadata.labels."%s" == "feast-operator"`, labelAppName),
		jq.Match(`.metadata.labels."%s" == "feastoperator"`, labelK8sPartOf),
		jq.Match(`.metadata.labels."%s" == "feastoperator"`, labelPartOf),
		jq.Match(`.metadata.labels."%s" == "controller-manager"`, labelControlPlane),
	))

	deploys := &appsv1.DeploymentList{}
	g.Expect(k8sClient.List(ctx, deploys,
		client.InNamespace(ft.operatorNamespace),
		client.MatchingLabels{odhComponentLabel: "true"},
	)).To(Succeed())
	g.Expect(deploys.Items).NotTo(BeEmpty(),
		"expected feast operand Deployments labeled %s=true in %s", odhComponentLabel, ft.operatorNamespace)
	for i := range deploys.Items {
		g.Expect(deploys.Items[i].Status.ReadyReplicas).To(BeNumerically(">=", 1),
			"Deployment %s should have ready replicas", deploys.Items[i].Name)
	}
}

func (ft *foundationTests) testReleaseStatus(t *testing.T) {
	g := NewWithT(t)

	platformCM := &corev1.ConfigMap{}
	g.Expect(k8sClient.Get(ctx, client.ObjectKey{
		Name:      feastoperatorcontroller.PlatformConfigCMName,
		Namespace: ft.operatorNamespace,
	}, platformCM)).To(Succeed())

	// A live OpenShift AI cluster already publishes platformVersion through
	// Platform or PlatformModule ownership of odh-data-config, and that
	// owner reverts a client update. A chart-only install has no such
	// owner, so emulate the platform handshake with a fixed version.
	expectedVersion := e2ePlatformVersion
	if configMapOwnedByPlatform(platformCM) {
		expectedVersion = platformCM.Data[feastoperatorcontroller.PlatformVersionKey]
		g.Expect(expectedVersion).NotTo(BeEmpty(), "platform-owned ConfigMap should publish platformVersion")
	} else {
		if platformCM.Data == nil {
			platformCM.Data = map[string]string{}
		}
		platformCM.Data[feastoperatorcontroller.PlatformVersionKey] = e2ePlatformVersion
		g.Expect(k8sClient.Update(ctx, platformCM)).To(Succeed())
	}

	g.Eventually(k.Get(ft.module)).WithContext(ctx).WithTimeout(timeout).WithPolling(interval).Should(And(
		jq.Match(`.status.releases | length > 0`),
		jq.Match(`.status.releases[] | select(.name == "Feast") | .version != ""`),
		jq.Match(`.status.releases[] | select(.name == "platform") | .version == "%s"`,
			expectedVersion),
	))
}

func configMapOwnedByPlatform(cm *corev1.ConfigMap) bool {
	for _, ref := range cm.GetOwnerReferences() {
		// RHOAI 3.7+ publishes odh-data-config via PlatformModule; older
		// layouts and some Kind/Platform-mode installs still use Platform.
		if ref.Kind == "Platform" || ref.Kind == "PlatformModule" {
			return true
		}
	}
	return false
}

func (ft *foundationTests) testPlatformLabels(t *testing.T) {
	g := NewWithT(t)
	module := ft.module.DeepCopy()

	g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(module), module)).To(Succeed())

	g.Eventually(k.Get(ft.workloadDeploy)).WithContext(ctx).WithTimeout(timeout).WithPolling(interval).Should(And(
		jq.Match(`.metadata.labels."%s" == "feastoperator"`, labelPartOf),
		jq.Match(`.metadata.labels."%s" == "true"`, odhComponentLabel),
		jq.Match(`.metadata.labels."%s" == "feast-operator"`, labelAppName),
		jq.Match(`.metadata.labels."%s" == "feastoperator"`, labelK8sPartOf),
		jq.Match(`.metadata.annotations."%s" == "%s"`,
			annotationInstanceName,
			module.GetName()),
		jq.Match(`.metadata.annotations."%s" == "%s"`,
			annotationInstanceUID,
			string(module.GetUID())),
		jq.Match(`.metadata.annotations."%s" != null and .metadata.annotations."%s" != ""`,
			annotationType, annotationType),
		jq.Match(`.metadata.annotations."%s" != null and .metadata.annotations."%s" != "" and .metadata.annotations."%s" != "unknown"`,
			annotationVersion, annotationVersion, annotationVersion),
	))
}

func (ft *foundationTests) testOwnerReferences(t *testing.T) {
	g := NewWithT(t)

	g.Eventually(k.Get(ft.workloadDeploy)).WithContext(ctx).WithTimeout(timeout).WithPolling(interval).Should(
		jq.Match(`.metadata.ownerReferences[] | select(.kind == "FeastOperator") | .name == "%s"`,
			componentsv1alpha1.FeastOperatorInstanceName),
	)
}

func (ft *foundationTests) testSingletonEnforced(t *testing.T) {
	g := NewWithT(t)

	invalid := &componentsv1alpha1.FeastOperator{
		ObjectMeta: metav1.ObjectMeta{Name: "not-the-singleton"},
	}

	err := k8sClient.Create(ctx, invalid)
	g.Expect(err).To(HaveOccurred())
	g.Expect(k8serr.IsInvalid(err) || k8serr.IsForbidden(err)).To(BeTrue(),
		"expected CEL singleton validation to reject %s: %v", invalid.Name, err)
	g.Expect(err.Error()).To(ContainSubstring(componentsv1alpha1.FeastOperatorInstanceName))
}

func (ft *foundationTests) testOperandServiceReachable(t *testing.T) {
	g := NewWithT(t)

	g.Eventually(k.Get(ft.workloadService)).WithContext(ctx).WithTimeout(timeout).WithPolling(interval).Should(And(
		jq.Match(`.spec.clusterIP != null and .spec.clusterIP != "" and .spec.clusterIP != "None"`),
		jq.Match(`.spec.ports | length > 0`),
	))

	g.Eventually(func(g Gomega) {
		slices := &discoveryv1.EndpointSliceList{}
		g.Expect(k8sClient.List(ctx, slices,
			client.InNamespace(ft.workloadService.Namespace),
			client.MatchingLabels{"kubernetes.io/service-name": ft.workloadService.Name},
		)).To(Succeed())
		g.Expect(slices.Items).NotTo(BeEmpty(),
			"expected EndpointSlices for Service %s/%s", ft.workloadService.Namespace, ft.workloadService.Name)

		ready := 0
		for i := range slices.Items {
			for _, ep := range slices.Items[i].Endpoints {
				if ep.Conditions.Ready == nil || *ep.Conditions.Ready {
					ready++
				}
			}
		}
		g.Expect(ready).To(BeNumerically(">", 0),
			"expected at least one ready endpoint for Service %s/%s", ft.workloadService.Namespace, ft.workloadService.Name)
	}).WithContext(ctx).WithTimeout(timeout).WithPolling(interval).Should(Succeed())
}

func (ft *foundationTests) testSpecProjectedToOperand(t *testing.T) {
	g := NewWithT(t)

	current := ft.module.DeepCopy()
	g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(current), current)).To(Succeed())
	var originalOIDC *common.GatewayOIDCSpec
	if current.Spec.OIDC != nil {
		originalOIDC = current.Spec.OIDC.DeepCopy()
	}

	t.Cleanup(func() {
		latest := ft.module.DeepCopy()
		if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(latest), latest); err != nil {
			return
		}
		restored := latest.DeepCopy()
		restored.Spec.OIDC = originalOIDC
		_ = k8sClient.Patch(ctx, restored, client.MergeFrom(latest))
	})

	patched := current.DeepCopy()
	patched.Spec.OIDC = &common.GatewayOIDCSpec{IssuerURL: testOIDCIssuerURL}
	g.Expect(k8sClient.Patch(ctx, patched, client.MergeFrom(current))).To(Succeed())

	g.Eventually(k.Get(ft.module)).WithContext(ctx).WithTimeout(timeout).WithPolling(interval).Should(And(
		jq.Match(`.spec.oidc.issuerURL == "%s"`, testOIDCIssuerURL),
		jq.Match(`.status.observedGeneration == .metadata.generation`),
		jq.Match(`.status.conditions[] | select(.type == "Ready") | .status == "True"`),
	))

	g.Eventually(k.Get(ft.workloadDeploy)).WithContext(ctx).WithTimeout(timeout).WithPolling(interval).Should(
		jq.Match(`.spec.template.spec.containers[] | select(.name == "manager") | .env[] | select(.name == "%s") | .value == "%s"`,
			oidcIssuerEnvName, testOIDCIssuerURL),
	)

	// Platform-managed spec field must not be overwritten on subsequent reconciles.
	g.Consistently(k.Get(ft.module)).WithContext(ctx).WithTimeout(10 * time.Second).WithPolling(interval).Should(
		jq.Match(`.spec.oidc.issuerURL == "%s"`, testOIDCIssuerURL),
	)
}

func (ft *foundationTests) testReadyFalseOnOperandFailure(t *testing.T) {
	g := NewWithT(t)

	g.Expect(k8sClient.Delete(ctx, ft.workloadDeploy.DeepCopy())).To(Succeed())

	g.Eventually(k.Get(ft.module)).WithContext(ctx).WithTimeout(timeout).WithPolling(500 * time.Millisecond).Should(And(
		jq.Match(`.status.conditions[] | select(.type == "Ready") | .status == "False"`),
		jq.Match(`.status.conditions[] | select(.type == "DeploymentsAvailable") | .status == "False"`),
	))

	eventuallyDeploymentReady(t, ft.workloadDeploy)
	g.Eventually(k.Get(ft.module)).WithContext(ctx).WithTimeout(timeout).WithPolling(interval).Should(And(
		jq.Match(`.status.phase == "Ready"`),
		jq.Match(`.status.conditions[] | select(.type == "Ready") | .status == "True"`),
		jq.Match(`.status.conditions[] | select(.type == "DeploymentsAvailable") | .status == "True"`),
	))
}

func (ft *foundationTests) testCleanupRemovesOperands(t *testing.T) {
	if !ft.createdByTest {
		t.Skip("FeastOperator is platform-managed; deleting it would be reverted by the platform operator")
	}

	g := NewWithT(t)

	componentLabels := client.MatchingLabels{odhComponentLabel: "true"}

	clusterRoles := &rbacv1.ClusterRoleList{}
	g.Expect(k8sClient.List(ctx, clusterRoles, componentLabels)).To(Succeed())
	g.Expect(clusterRoles.Items).NotTo(BeEmpty(),
		"expected operand ClusterRoles labeled %s=true before cleanup", odhComponentLabel)

	clusterRoleBindings := &rbacv1.ClusterRoleBindingList{}
	g.Expect(k8sClient.List(ctx, clusterRoleBindings, componentLabels)).To(Succeed())
	g.Expect(clusterRoleBindings.Items).NotTo(BeEmpty(),
		"expected operand ClusterRoleBindings labeled %s=true before cleanup", odhComponentLabel)

	g.Expect(k8sClient.Delete(ctx, ft.module)).To(Succeed())

	waitForDeleted(t, ft.workloadDeploy)
	waitForDeleted(t, ft.workloadService)
	waitForLabeledResourcesGone(t, &rbacv1.ClusterRoleList{}, componentLabels)
	waitForLabeledResourcesGone(t, &rbacv1.ClusterRoleBindingList{}, componentLabels)
	waitForSingletonDeleted(t, ft.module)
}
