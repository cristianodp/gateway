// Copyright Envoy Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package kubernetes

import (
	"context"
	"reflect"
	"strings"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	kerrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/sets"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// secretGroupKind is the GroupKind of Secrets, whose watched namespaces can be restricted.
var secretGroupKind = schema.GroupKind{Group: corev1.GroupName, Kind: "Secret"}

// mutateByObject finds the existing ByObject entry for the Go type of obj and mutates it.
// The map is keyed by pointer, so looking up by type avoids adding duplicate entries for
// the same type, which controller-runtime would resolve nondeterministically.
// A new entry keyed by obj is created when none exists.
func mutateByObject(m map[client.Object]cache.ByObject, obj client.Object, mutate func(*cache.ByObject)) {
	key := obj
	for k := range m {
		if reflect.TypeOf(k) == reflect.TypeOf(obj) {
			key = k
			break
		}
	}
	byObject := m[key]
	mutate(&byObject)
	m[key] = byObject
}

// applySecretNamespaces scopes the Secret cache to the given namespaces plus the controller
// namespace, preserving the other ByObject settings such as UnsafeDisableDeepCopy.
// It must run after all other ByObject configuration.
func applySecretNamespaces(m map[client.Object]cache.ByObject, namespaces []string, controllerNS string) {
	if len(namespaces) == 0 {
		return
	}
	mutateByObject(m, &corev1.Secret{}, func(b *cache.ByObject) {
		b.Namespaces = make(map[string]cache.Config, len(namespaces)+1)
		for _, ns := range namespaces {
			b.Namespaces[ns] = cache.Config{}
		}
		b.Namespaces[controllerNS] = cache.Config{}
	})
}

// secretScopedClient wraps a client.Client so that reads of Secrets in namespaces outside
// the watched Secret namespaces behave as if the Secret does not exist, instead of
// returning the cache's "unknown namespace" error.
type secretScopedClient struct {
	client.Client
	log logr.Logger
	// namespaces holds the namespaces Secrets are watched in.
	namespaces sets.Set[string]
}

// newSecretScopedClient returns c wrapped with Secret namespace scoping, or c itself
// when Secrets are not restricted.
func newSecretScopedClient(c client.Client, log logr.Logger, namespaces []string, controllerNS string) client.Client {
	if len(namespaces) == 0 {
		return c
	}
	return &secretScopedClient{
		Client:     c,
		log:        log,
		namespaces: sets.New(namespaces...).Insert(controllerNS),
	}
}

// Get returns a NotFound error for Secrets outside the watched Secret namespaces.
func (c *secretScopedClient) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if c.outOfScope(obj, key.Namespace) {
		c.log.V(1).Info("Secret outside watched namespaces", "namespace", key.Namespace, "name", key.Name)
		return kerrors.NewNotFound(corev1.Resource("secrets"), key.Name)
	}
	return c.Client.Get(ctx, key, obj, opts...)
}

// List returns an empty list when listing Secrets in a namespace outside the watched Secret
// namespaces. Listing across all namespaces is served by the scoped cache.
func (c *secretScopedClient) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	listOpts := &client.ListOptions{}
	listOpts.ApplyOptions(opts)
	if c.outOfScope(list, listOpts.Namespace) {
		return meta.SetList(list, nil)
	}
	return c.Client.List(ctx, list, opts...)
}

// outOfScope reports whether obj is a Secret, or a list of Secrets, in a namespace that is
// not watched for Secrets.
func (c *secretScopedClient) outOfScope(obj runtime.Object, namespace string) bool {
	if namespace == "" || c.namespaces.Has(namespace) {
		return false
	}
	gvk, err := c.GroupVersionKindFor(obj)
	if err != nil {
		return false
	}
	gk := gvk.GroupKind()
	gk.Kind = strings.TrimSuffix(gk.Kind, "List")
	return gk == secretGroupKind
}
