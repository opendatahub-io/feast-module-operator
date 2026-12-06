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
	"testing"

	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

type dchConfigListReader struct {
	client.Reader
	fieldSelector string
}

func (r *dchConfigListReader) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	if _, ok := list.(*corev1.ConfigMapList); ok {
		listOpts := (&client.ListOptions{}).ApplyOptions(opts)
		if listOpts.FieldSelector != nil {
			r.fieldSelector = listOpts.FieldSelector.String()
		}
	}
	return r.Reader.List(ctx, list, opts...)
}

func TestDCHCleanupScopesConfigMapLookup(t *testing.T) {
	m, rr := newDCHTestRequest(t, false)
	config := newDCHCleanupConfig(t, rr)
	for i := range 256 {
		cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{
			Name:      fmt.Sprintf("unrelated-config-%03d", i),
			Namespace: fmt.Sprintf("unrelated-ns-%03d", i),
		}}
		require.NoError(t, rr.Client.Create(t.Context(), cm))
	}

	reader := &dchConfigListReader{Reader: rr.Client}
	m.reader = reader

	pending, err := m.deleteDCHService(t.Context(), rr)
	require.NoError(t, err)
	require.True(t, pending)
	require.Equal(t, fields.OneTermEqualSelector("metadata.name", dchConfigName).String(), reader.fieldSelector)
	require.NoError(t, rr.Client.Get(t.Context(), client.ObjectKeyFromObject(config), config))
	require.Equal(t, "Removed", config.Data[dchManagementStateKey])
}

func TestDCHCleanupRequiresCurrentAcknowledgmentEvenWithoutApplications(t *testing.T) {
	m, rr := newDCHTestRequest(t, false)
	config := newDCHCleanupConfig(t, rr)
	config.Annotations = map[string]string{dchCleanupRequest: "old", dchCleanupAcknowledged: "old"}
	require.NoError(t, rr.Client.Update(t.Context(), config))
	pending, err := m.deleteDCHService(t.Context(), rr)
	require.NoError(t, err)
	require.True(t, pending)
	require.NoError(t, rr.Client.Get(t.Context(), client.ObjectKeyFromObject(config), config))
	token := config.Annotations[dchCleanupRequest]
	require.NotEmpty(t, token)
	require.NotEqual(t, "old", token)
	pending, err = m.deleteDCHService(t.Context(), rr)
	require.NoError(t, err)
	require.True(t, pending, "missing finalizer from an older controller is not cleanup success")
	require.NoError(t, rr.Client.Get(t.Context(), client.ObjectKeyFromObject(config), config))
	require.Equal(t, token, config.Annotations[dchCleanupRequest], "retry must not rotate the request")
	acknowledgeDCHCleanup(t, rr, config)
	pending, err = m.deleteDCHService(t.Context(), rr)
	require.NoError(t, err)
	require.False(t, pending)
}

func TestDCHCleanupAcknowledgmentCannotBypassApplicationFinalizer(t *testing.T) {
	m, rr := newDCHTestRequest(t, false)
	config := newDCHCleanupConfig(t, rr)
	service := newDCHService(dchNamespaceODH)
	service.SetFinalizers([]string{dchApplicationFinalizer})
	require.NoError(t, rr.Client.Create(t.Context(), service))
	_, err := m.deleteDCHService(t.Context(), rr)
	require.NoError(t, err)
	acknowledgeDCHCleanup(t, rr, config)
	pending, err := m.deleteDCHService(t.Context(), rr)
	require.NoError(t, err)
	require.True(t, pending)
	require.NoError(t, rr.Client.Get(t.Context(), client.ObjectKeyFromObject(service), service))
	require.True(t, service.GetDeletionTimestamp().IsZero())
}

func TestDCHControllerStopsBeforeConfigurationIsDeleted(t *testing.T) {
	m, rr := newDCHTestRequest(t, false)
	config := newDCHCleanupConfig(t, rr)
	deployment := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: dchDeploymentName, Namespace: dchTestNamespace}}
	require.NoError(t, controllerutil.SetControllerReference(rr.Instance, deployment, rr.Client.Scheme()))
	deployment.Finalizers = []string{"test.opendatahub.io/pods-still-running"}
	require.NoError(t, rr.Client.Create(t.Context(), deployment))
	_, err := m.deleteDCHService(t.Context(), rr)
	require.NoError(t, err)
	acknowledgeDCHCleanup(t, rr, config)
	require.Error(t, m.prepareDataConnectHub(t.Context(), rr))
	require.NoError(t, rr.Client.Get(t.Context(), client.ObjectKeyFromObject(config), &corev1.ConfigMap{}))
	require.NoError(t, rr.Client.Get(t.Context(), client.ObjectKeyFromObject(deployment), deployment))
	require.False(t, deployment.DeletionTimestamp.IsZero())
}
