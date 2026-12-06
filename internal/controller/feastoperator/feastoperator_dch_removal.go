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
	"fmt"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/uuid"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	componentApi "github.com/opendatahub-io/feast-module-operator/api/components/v1alpha1"
	odhtypes "github.com/opendatahub-io/opendatahub-operator/v2/pkg/controller/types"
)

const (
	dchManagementStateKey   = "capability.managementState"
	dchCleanupRequest       = "dataconnecthub.opendatahub.io/cleanup-request"
	dchCleanupAcknowledged  = "dataconnecthub.opendatahub.io/cleanup-acknowledged"
	dchCleanupFinalizer     = "dataconnecthub.opendatahub.io/capability-cleanup"
	dchApplicationFinalizer = "dataconnecthub.opendatahub.io/finalizer"
)

// A fresh request token on each Managed -> Removed transition prevents an old
// acknowledgment or an older controller's missing finalizer from being treated
// as current cleanup success. The controller must acknowledge this exact token.
// An unavailable/incompatible controller fails closed; there is no automatic
// timeout that could orphan application finalizers or leave serving pods alive.
func (m *Module) reconcileDCHRemoval(ctx context.Context, rr *odhtypes.ReconciliationRequest) (bool, error) {
	var configs corev1.ConfigMapList
	if err := m.dchReader(rr).List(ctx, &configs, client.MatchingFields{"metadata.name": dchConfigName}); err != nil {
		return false, fmt.Errorf("listing DCH cleanup configuration: %w", err)
	}
	var services unstructured.UnstructuredList
	services.SetGroupVersionKind(dchServiceGVK.GroupVersion().WithKind("DataConnectServiceList"))
	if err := m.dchReader(rr).List(ctx, &services); err != nil && !apierrors.IsNotFound(err) && !meta.IsNoMatchError(err) {
		return false, fmt.Errorf("listing DCH cleanup obligations: %w", err)
	}
	ownedConfigs := 0
	pending := false
	for i := range configs.Items {
		cm := &configs.Items[i]
		if cm.Name != dchConfigName || !ownedByDataModule(cm, rr.Instance.(*componentApi.FeastOperator)) {
			continue
		}
		ownedConfigs++
		if cm.Data[dchManagementStateKey] != "Removed" || cm.Annotations[dchCleanupRequest] == "" {
			if cm.Data == nil {
				cm.Data = map[string]string{}
			}
			if cm.Annotations == nil {
				cm.Annotations = map[string]string{}
			}
			cm.Data[dchManagementStateKey] = "Removed"
			cm.Annotations[dchCleanupRequest] = string(uuid.NewUUID())
			if err := rr.Client.Update(ctx, cm); err != nil {
				return false, fmt.Errorf("signaling DCH cleanup: %w", err)
			}
			pending = true
			continue
		}
		if cm.Annotations[dchCleanupAcknowledged] != cm.Annotations[dchCleanupRequest] || controllerutil.ContainsFinalizer(cm, dchCleanupFinalizer) {
			pending = true
		}
	}
	for i := range services.Items {
		if controllerutil.ContainsFinalizer(&services.Items[i], dchApplicationFinalizer) {
			if ownedConfigs == 0 {
				return true, fmt.Errorf("DCH application cleanup requires its module-owned configuration; restore %s before removing dc-controller", dchConfigName)
			}
			pending = true
		}
	}
	if pending {
		return true, nil
	}
	// Keep the Removed configuration available until every controller pod has
	// stopped. Otherwise a still-running controller could see missing config as
	// standalone defaults and recreate the preserved applications' workloads.
	deployment := &appsv1.Deployment{}
	if err := m.dchReader(rr).Get(ctx, client.ObjectKey{Namespace: m.cfg.ApplicationsNamespace, Name: dchDeploymentName}, deployment); err != nil {
		return false, client.IgnoreNotFound(err)
	}
	if !ownedByDataModule(deployment, rr.Instance.(*componentApi.FeastOperator)) {
		return false, fmt.Errorf("refusing to remove dc-controller not owned by this Data module")
	}
	if deployment.DeletionTimestamp.IsZero() {
		uid := deployment.UID
		if err := rr.Client.Delete(ctx, deployment, client.PropagationPolicy(metav1.DeletePropagationForeground),
			&client.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &uid}}); client.IgnoreNotFound(err) != nil {
			return false, err
		}
	}
	return true, nil
}
