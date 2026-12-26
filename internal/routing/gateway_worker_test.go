package routing

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/divergedev/diverge/api/v1alpha1"
)

func TestGatewayRouter_Reconcile_ModeNone_CreatesNoRoutes(t *testing.T) {
	cases := []struct {
		name string
		env  *v1alpha1.Environment
	}{
		{
			name: "http worker with ChangedServices",
			env: &v1alpha1.Environment{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "worker-http",
					Namespace: "default",
				},
				Spec: v1alpha1.EnvironmentSpec{
					Deploy: v1alpha1.EnvironmentDeploy{
						Namespace:       "create",
						ChangedServices: []string{"queue-worker"},
					},
					Routing: v1alpha1.EnvironmentRouting{
						Mode: "none",
					},
				},
			},
		},
		{
			name: "grpc worker with ServiceConfig and whitespace/mixed case mode",
			env: &v1alpha1.Environment{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "worker-grpc",
					Namespace: "default",
				},
				Spec: v1alpha1.EnvironmentSpec{
					Deploy: v1alpha1.EnvironmentDeploy{
						Namespace:       "create",
						ChangedServices: []string{"bg-worker"},
					},
					Routing: v1alpha1.EnvironmentRouting{
						Mode: "  NoNe  ",
					},
					ServiceConfig: &v1alpha1.ServicePreviewConfig{
						ServiceName: "bg-worker",
						Protocol:    "grpc",
						Port:        9090,
					},
				},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := fake.NewClientBuilder().Build()
			r := &GatewayRouter{Client: c, Namespace: "default"}

			require.NoError(t, r.Reconcile(context.Background(), tc.env))

			namespaces := []string{tc.env.Namespace, tc.env.PreviewNamespace()}
			gvks := []struct {
				apiVersion string
				listKind   string
			}{
				{"gateway.networking.k8s.io/v1", "HTTPRouteList"},
				{"gateway.networking.k8s.io/v1", "GRPCRouteList"},
				{"gateway.networking.k8s.io/v1beta1", "ReferenceGrantList"},
			}

			for _, ns := range namespaces {
				for _, gvk := range gvks {
					var list unstructured.UnstructuredList
					list.SetAPIVersion(gvk.apiVersion)
					list.SetKind(gvk.listKind)
					require.NoError(t, c.List(context.Background(), &list, client.InNamespace(ns)))
					assert.Empty(t, list.Items, "expected zero %s objects in namespace %s", gvk.listKind, ns)
				}
			}

			// Teardown must remain idempotent when no routes exist.
			require.NoError(t, r.Teardown(context.Background(), tc.env))
			require.NoError(t, r.Teardown(context.Background(), tc.env))
		})
	}
}

func TestGatewayRouter_Teardown_ModeNone_DeletesPreexistingRoutes(t *testing.T) {
	c := fake.NewClientBuilder().Build()
	r := &GatewayRouter{Client: c, Namespace: "default"}

	env := &v1alpha1.Environment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "worker-migrated",
			Namespace: "default",
		},
		Spec: v1alpha1.EnvironmentSpec{
			Deploy: v1alpha1.EnvironmentDeploy{
				ChangedServices: []string{"worker"},
			},
			Routing: v1alpha1.EnvironmentRouting{
				Mode: "none",
			},
		},
	}

	route := &unstructured.Unstructured{}
	route.SetAPIVersion("gateway.networking.k8s.io/v1")
	route.SetKind("HTTPRoute")
	route.SetName("worker-migrated-worker")
	route.SetNamespace("default")
	route.SetLabels(map[string]string{
		"divergedev.com/environment": "worker-migrated",
		"divergedev.com/managed-by":  "diverge",
	})
	require.NoError(t, c.Create(context.Background(), route))

	require.NoError(t, r.Teardown(context.Background(), env))

	err := c.Get(context.Background(), client.ObjectKey{Name: "worker-migrated-worker", Namespace: "default"}, route)
	assert.Error(t, err, "preexisting HTTPRoute should be cleaned up during Teardown")

	// Second teardown call remains a clean no-op.
	require.NoError(t, r.Teardown(context.Background(), env))
}
