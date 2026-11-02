// Copyright Envoy Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

//go:build e2e

package tests

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	gwapiv1 "sigs.k8s.io/gateway-api/apis/v1"
	"sigs.k8s.io/gateway-api/conformance/utils/http"
	"sigs.k8s.io/gateway-api/conformance/utils/kubernetes"
	"sigs.k8s.io/gateway-api/conformance/utils/suite"
	tlsutils "sigs.k8s.io/gateway-api/conformance/utils/tls"
)

func init() {
	SecretNamespacesTests = append(SecretNamespacesTests, SecretNamespacesTest)
}

// Prerequisites the make target sets up:
//   - test/config/helm/secret-namespaces.yaml restricts Secrets to
//     gateway-conformance-infra via watch.secretNamespaces, which also makes
//     the chart drop cluster-wide Secret RBAC.

// SecretNamespacesTest verifies that Envoy Gateway works without
// cluster-wide Secret access when Secrets are restricted to a set of namespaces.
var SecretNamespacesTest = suite.ConformanceTest{
	ShortName:   "SecretNamespaces",
	Description: "Secrets are only watched in the namespaces listed in watch.secretNamespaces",
	Manifests:   []string{"testdata/secret-namespaces.yaml"},
	Test: func(t *testing.T, s *suite.ConformanceTestSuite) {
		ns := ConformanceInfraNamespace
		gwNN := types.NamespacedName{Name: "secret-namespaces-gateway", Namespace: ns}
		outOfScopeGwNN := types.NamespacedName{
			Name:      "secret-namespaces-out-of-scope-gateway",
			Namespace: "gateway-conformance-web-backend",
		}
		routeNN := types.NamespacedName{Name: "secret-namespaces-route", Namespace: "gateway-conformance-web-backend"}

		t.Run("Envoy Gateway has no cluster-wide Secret access", func(t *testing.T) {
			require.False(t, envoyGatewayCanListSecrets(t, s.Client, ""), "list secrets at cluster scope")
			require.False(t, envoyGatewayCanListSecrets(t, s.Client, "gateway-conformance-web-backend"),
				"list secrets in gateway-conformance-web-backend")
			require.True(t, envoyGatewayCanListSecrets(t, s.Client, ns), "list secrets in %s", ns)
		})

		t.Run("Listener with a certificate outside the watched namespaces is not resolved", func(t *testing.T) {
			kubernetes.GatewayListenersMustHaveConditions(t, s.Client, s.TimeoutConfig, outOfScopeGwNN, []metav1.Condition{{
				Type:   string(gwapiv1.ListenerConditionResolvedRefs),
				Status: metav1.ConditionFalse,
				Reason: string(gwapiv1.ListenerReasonInvalidCertificateRef),
			}}, "https")
		})

		t.Run("Envoy Gateway does not fail to watch Secrets", func(t *testing.T) {
			pods := &corev1.PodList{}
			require.NoError(t, s.Client.List(context.Background(), pods,
				client.InNamespace("envoy-gateway-system"), client.MatchingLabels{"control-plane": "envoy-gateway"}))
			require.NotEmpty(t, pods.Items)
			for _, pod := range pods.Items {
				logs, err := s.Clientset.CoreV1().Pods(pod.Namespace).
					GetLogs(pod.Name, &corev1.PodLogOptions{Container: "envoy-gateway"}).
					DoRaw(context.Background())
				require.NoError(t, err)
				for _, line := range strings.Split(string(logs), "\n") {
					if strings.Contains(line, "*v1.Secret") &&
						(strings.Contains(line, "Failed to watch") || strings.Contains(line, "forbidden")) {
						t.Errorf("unexpected Secret watch error in %s logs: %s", pod.Name, line)
					}
				}
			}
		})
		t.Run("Listener with a certificate in a watched namespace serves traffic", func(t *testing.T) {
			gwAddr := kubernetes.GatewayAndHTTPRoutesMustBeAccepted(t, s.Client, s.TimeoutConfig, s.ControllerName,
				kubernetes.NewGatewayRef(gwNN, "https"), routeNN)

			certNN := types.NamespacedName{Name: "tls-validity-checks-certificate", Namespace: ns}
			serverCertificate, _, _, err := GetTLSSecret(s.Client, certNN)
			require.NoError(t, err)

			tlsutils.MakeTLSRequestAndExpectEventuallyConsistentResponse(t, s.RoundTripper, s.TimeoutConfig,
				gwAddr, serverCertificate, nil, nil, "example.org", http.ExpectedResponse{
					Request:   http.Request{Host: "example.org", Path: "/"},
					Response:  http.Response{StatusCodes: []int{200}},
					Backend:   "web-backend",
					Namespace: routeNN.Namespace,
				})
		})
	},
}

// envoyGatewayCanListSecrets reports whether the Envoy Gateway service account may list Secrets
// in namespace, or at cluster scope when namespace is empty.
func envoyGatewayCanListSecrets(t *testing.T, c client.Client, namespace string) bool {
	t.Helper()
	sar := &authorizationv1.SubjectAccessReview{
		Spec: authorizationv1.SubjectAccessReviewSpec{
			User: "system:serviceaccount:envoy-gateway-system:envoy-gateway",
			ResourceAttributes: &authorizationv1.ResourceAttributes{
				Namespace: namespace,
				Verb:      "list",
				Resource:  "secrets",
			},
		},
	}
	require.NoError(t, c.Create(context.Background(), sar))
	return sar.Status.Allowed
}
