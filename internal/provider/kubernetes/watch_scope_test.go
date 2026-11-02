// Copyright Envoy Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package kubernetes

import (
	"context"
	"reflect"
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	kerrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	fakeclient "sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/envoyproxy/gateway/internal/envoygateway"
)

// byObjectFor returns the entry for the Go type of obj and asserts there is exactly one.
func byObjectFor(t *testing.T, m map[client.Object]cache.ByObject, obj client.Object) (cache.ByObject, bool) {
	t.Helper()
	var (
		found cache.ByObject
		count int
	)
	for k, v := range m {
		if reflect.TypeOf(k) == reflect.TypeOf(obj) {
			found = v
			count++
		}
	}
	require.LessOrEqual(t, count, 1, "duplicate ByObject entries for %T", obj)
	return found, count == 1
}

func TestSetByObjectNoDuplicateKeys(t *testing.T) {
	m := map[client.Object]cache.ByObject{
		&corev1.Secret{}: {UnsafeDisableDeepCopy: new(true)},
	}

	setByObject(m, &corev1.Secret{}, cache.ByObject{
		Namespaces: map[string]cache.Config{"ns": {}},
	})
	mutateByObject(m, &corev1.Secret{}, func(b *cache.ByObject) {
		b.UnsafeDisableDeepCopy = new(true)
	})
	setByObject(m, &appsv1.Deployment{}, cache.ByObject{})

	require.Len(t, m, 2)
	secret, ok := byObjectFor(t, m, &corev1.Secret{})
	require.True(t, ok)
	require.Equal(t, map[string]cache.Config{"ns": {}}, secret.Namespaces)
	require.True(t, *secret.UnsafeDisableDeepCopy)
}

func TestApplySecretNamespaces(t *testing.T) {
	const controllerNS = "envoy-gateway-system"

	testCases := []struct {
		name       string
		byObjects  map[client.Object]cache.ByObject
		namespaces []string
		expected   map[string]cache.Config
	}{
		{
			name:      "no secret namespaces leaves the entry unchanged",
			byObjects: map[client.Object]cache.ByObject{&corev1.Secret{}: {UnsafeDisableDeepCopy: new(true)}},
			expected:  nil,
		},
		{
			name:       "secret namespaces scope the entry and keep the deepcopy flag",
			byObjects:  map[client.Object]cache.ByObject{&corev1.Secret{}: {UnsafeDisableDeepCopy: new(true)}},
			namespaces: []string{"gateways"},
			expected:   map[string]cache.Config{"gateways": {}, controllerNS: {}},
		},
		{
			name: "secret namespaces replace the watched namespaces",
			byObjects: map[client.Object]cache.ByObject{&corev1.Secret{}: {
				UnsafeDisableDeepCopy: new(true),
				Namespaces:            map[string]cache.Config{"gateways": {}, "app-ns": {}, controllerNS: {}},
			}},
			namespaces: []string{"gateways"},
			expected:   map[string]cache.Config{"gateways": {}, controllerNS: {}},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			applySecretNamespaces(tc.byObjects, tc.namespaces, controllerNS)
			secret, ok := byObjectFor(t, tc.byObjects, &corev1.Secret{})
			require.True(t, ok)
			require.Equal(t, tc.expected, secret.Namespaces)
			require.True(t, *secret.UnsafeDisableDeepCopy)
		})
	}
}

func TestSecretScopedClient(t *testing.T) {
	const controllerNS = "envoy-gateway-system"
	secret := func(ns string) *corev1.Secret {
		return &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "tls", Namespace: ns}}
	}
	configMap := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "cm", Namespace: "other"}}

	fake := fakeclient.NewClientBuilder().
		WithScheme(envoygateway.GetScheme()).
		WithObjects(secret("gateways"), secret("other"), secret(controllerNS), configMap).
		Build()

	t.Run("no secret namespaces returns the client unchanged", func(t *testing.T) {
		require.Same(t, fake, newSecretScopedClient(fake, logr.Discard(), nil, controllerNS))
	})

	c := newSecretScopedClient(fake, logr.Discard(), []string{"gateways"}, controllerNS)
	ctx := context.Background()

	t.Run("get in allowed namespace", func(t *testing.T) {
		require.NoError(t, c.Get(ctx, client.ObjectKey{Namespace: "gateways", Name: "tls"}, &corev1.Secret{}))
	})

	t.Run("get in controller namespace", func(t *testing.T) {
		require.NoError(t, c.Get(ctx, client.ObjectKey{Namespace: controllerNS, Name: "tls"}, &corev1.Secret{}))
	})

	t.Run("get in disallowed namespace is not found", func(t *testing.T) {
		err := c.Get(ctx, client.ObjectKey{Namespace: "other", Name: "tls"}, &corev1.Secret{})
		require.True(t, kerrors.IsNotFound(err), "expected NotFound, got %v", err)
		require.Contains(t, err.Error(), `secrets "tls" not found`)
	})

	t.Run("get secret metadata in disallowed namespace is not found", func(t *testing.T) {
		obj := &metav1.PartialObjectMetadata{}
		obj.SetGroupVersionKind(corev1.SchemeGroupVersion.WithKind("Secret"))
		err := c.Get(ctx, client.ObjectKey{Namespace: "other", Name: "tls"}, obj)
		require.True(t, kerrors.IsNotFound(err), "expected NotFound, got %v", err)
	})

	t.Run("get other kind passes through", func(t *testing.T) {
		require.NoError(t, c.Get(ctx, client.ObjectKey{Namespace: "other", Name: "cm"}, &corev1.ConfigMap{}))
	})

	t.Run("list in disallowed namespace is empty", func(t *testing.T) {
		list := &corev1.SecretList{}
		require.NoError(t, c.List(ctx, list, client.InNamespace("other")))
		require.Empty(t, list.Items)
	})

	t.Run("list in allowed namespace passes through", func(t *testing.T) {
		list := &corev1.SecretList{}
		require.NoError(t, c.List(ctx, list, client.InNamespace("gateways")))
		require.Len(t, list.Items, 1)
	})

	t.Run("list across all namespaces passes through", func(t *testing.T) {
		list := &corev1.SecretList{}
		require.NoError(t, c.List(ctx, list))
		require.Len(t, list.Items, 3)
	})

	t.Run("list other kind passes through", func(t *testing.T) {
		list := &corev1.ConfigMapList{}
		require.NoError(t, c.List(ctx, list, client.InNamespace("other")))
		require.Len(t, list.Items, 1)
	})

	t.Run("object without a known kind is not restricted", func(t *testing.T) {
		require.False(t, c.(*secretScopedClient).outOfScope(&unstructured.Unstructured{}, "other"))
	})
}
