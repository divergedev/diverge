package server

import (
	"context"
	"encoding/json"
	"net/http"
	"regexp"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	clifake "sigs.k8s.io/controller-runtime/pkg/client/fake"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	pb "github.com/divergedev/diverge/api/gen/diverge/v1alpha1"
	divergev1alpha1 "github.com/divergedev/diverge/api/v1alpha1"
	"github.com/divergedev/diverge/internal/server/auth"
)

func newGammaTestCRDClient() client.Client {
	scheme := runtime.NewScheme()
	_ = corev1.AddToScheme(scheme)
	_ = divergev1alpha1.AddToScheme(scheme)
	return clifake.NewClientBuilder().WithScheme(scheme).Build()
}

func getGammaHTTPRoute(ctx context.Context, c client.Client, ns, name string) (*unstructured.Unstructured, error) {
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(gammaHTTPRouteGVK)
	err := c.Get(ctx, client.ObjectKey{Namespace: ns, Name: name}, u)
	return u, err
}

func TestGammaTunnelRouteName(t *testing.T) {
	dns1123Re := regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`)

	t.Run("short dns-1123 names keep exact format", func(t *testing.T) {
		assert.Equal(t, "diverge-tunnel-pr-42-api", gammaTunnelRouteName("pr-42", "api"))
	})

	t.Run("long names truncate deterministically <= 63 chars with hash suffix", func(t *testing.T) {
		env := "pr-1234567890-very-long-environment-name"
		svcA := "payments-settlement-gateway-service-v1"
		svcB := "payments-settlement-gateway-service-v2"

		nameA1 := gammaTunnelRouteName(env, svcA)
		nameA2 := gammaTunnelRouteName(env, svcA)
		nameB := gammaTunnelRouteName(env, svcB)

		assert.Equal(t, nameA1, nameA2, "route name must be deterministic")
		assert.NotEqual(t, nameA1, nameB, "distinct long inputs must not collide")
		assert.LessOrEqual(t, len(nameA1), 63)
		assert.LessOrEqual(t, len(nameB), 63)
		assert.Regexp(t, dns1123Re, nameA1)
		assert.Regexp(t, dns1123Re, nameB)
	})

	t.Run("uppercase or punctuation sanitizes with hash suffix", func(t *testing.T) {
		name1 := gammaTunnelRouteName("PR_42", "My.Service")
		name2 := gammaTunnelRouteName("pr-42", "my-service")
		assert.LessOrEqual(t, len(name1), 63)
		assert.Regexp(t, dns1123Re, name1)
		assert.NotEqual(t, name1, name2)
	})
}

func TestParseTunnelProxyServiceAddr(t *testing.T) {
	svc, ns, port := parseTunnelProxyServiceAddr("diverge-tunnel-proxy.diverge-system.svc.cluster.local:18081")
	assert.Equal(t, "diverge-tunnel-proxy", svc)
	assert.Equal(t, "diverge-system", ns)
	assert.Equal(t, int32(18081), port)

	svc, ns, port = parseTunnelProxyServiceAddr("http://custom-proxy.platform.svc:8081/ignored")
	assert.Equal(t, "custom-proxy", svc)
	assert.Equal(t, "platform", ns)
	assert.Equal(t, int32(8081), port)

	svc, ns, port = parseTunnelProxyServiceAddr("")
	assert.Empty(t, svc)
	assert.Empty(t, ns)
	assert.Zero(t, port)
}

func TestTunnelManager_ReconcileAndDeleteGammaHTTPRoute(t *testing.T) {
	ctx := context.Background()
	crdClient := newGammaTestCRDClient()

	tm := NewTunnelManagerWithConfig(TunnelManagerConfig{
		CRDClient:               crdClient,
		CreatePerTunnelServices: ptr.To(false),
		EnableGammaTunnels:      true,
		TunnelProxyServiceName:  "custom-tunnel-proxy",
		TunnelProxyNamespace:    "diverge-system",
		TunnelProxyPort:         8081,
		AllowedNamespaces:       []string{"payments"},
	})

	require.NoError(t, tm.reconcileGammaTunnelRoute(ctx, "payments", "pr-101", "orders-api", "tid-1", ""))

	routeName := gammaTunnelRouteName("pr-101", "orders-api")
	u, err := getGammaHTTPRoute(ctx, crdClient, "payments", routeName)
	require.NoError(t, err)

	assert.Equal(t, "gateway.networking.k8s.io/v1", u.GetAPIVersion())
	assert.Equal(t, "HTTPRoute", u.GetKind())
	assert.Equal(t, map[string]string{
		"divergedev.com/managed-by":  "diverge",
		"divergedev.com/role":        "tunnel",
		"divergedev.com/environment": "pr-101",
	}, u.GetLabels())

	// Decode strictly into typed gatewayv1.HTTPRoute to verify spec compliance.
	raw, err := json.Marshal(u.Object)
	require.NoError(t, err)
	var typed gatewayv1.HTTPRoute
	require.NoError(t, json.Unmarshal(raw, &typed))

	require.Len(t, typed.Spec.ParentRefs, 1)
	parent := typed.Spec.ParentRefs[0]
	require.NotNil(t, parent.Group)
	assert.Equal(t, gatewayv1.Group(""), *parent.Group)
	require.NotNil(t, parent.Kind)
	assert.Equal(t, gatewayv1.Kind("Service"), *parent.Kind)
	assert.Equal(t, gatewayv1.ObjectName("orders-api"), parent.Name)
	require.NotNil(t, parent.Namespace)
	assert.Equal(t, gatewayv1.Namespace("payments"), *parent.Namespace)

	require.Len(t, typed.Spec.Rules, 1)
	rule := typed.Spec.Rules[0]
	require.Len(t, rule.Matches, 1)
	require.Len(t, rule.Matches[0].Headers, 1)
	hdr := rule.Matches[0].Headers[0]
	require.NotNil(t, hdr.Type)
	assert.Equal(t, gatewayv1.HeaderMatchExact, *hdr.Type)
	assert.Equal(t, gatewayv1.HTTPHeaderName("x-diverge-env"), hdr.Name)
	assert.Equal(t, "pr-101", hdr.Value)

	require.Len(t, rule.Filters, 1)
	assert.Equal(t, gatewayv1.HTTPRouteFilterRequestHeaderModifier, rule.Filters[0].Type)
	require.NotNil(t, rule.Filters[0].RequestHeaderModifier)
	assert.Equal(t, []gatewayv1.HTTPHeader{
		{Name: "X-Diverge-Env", Value: "pr-101"},
		{Name: "X-Diverge-Service", Value: "orders-api"},
		{Name: "X-Diverge-Namespace", Value: "payments"},
	}, rule.Filters[0].RequestHeaderModifier.Set)

	require.Len(t, rule.BackendRefs, 1)
	bRef := rule.BackendRefs[0]
	assert.Equal(t, gatewayv1.ObjectName("custom-tunnel-proxy"), bRef.Name)
	require.NotNil(t, bRef.Namespace)
	assert.Equal(t, gatewayv1.Namespace("diverge-system"), *bRef.Namespace)
	require.NotNil(t, bRef.Port)
	assert.Equal(t, gatewayv1.PortNumber(8081), *bRef.Port)

	// Reconcile update with new tunnel ID should update cleanly in place.
	require.NoError(t, tm.reconcileGammaTunnelRoute(ctx, "payments", "pr-101", "orders-api", "tid-2", ""))
	updated, err := getGammaHTTPRoute(ctx, crdClient, "payments", routeName)
	require.NoError(t, err)
	assert.Equal(t, "tid-2", updated.GetAnnotations()[gammaTunnelIDAnnotation])

	// Stale tunnel ID delete must not remove the replacement route.
	tm.deleteGammaTunnelRoute(ctx, "payments", "pr-101", "orders-api", "tid-1")
	_, err = getGammaHTTPRoute(ctx, crdClient, "payments", routeName)
	require.NoError(t, err)

	// Current tunnel ID delete removes the route cleanly.
	tm.deleteGammaTunnelRoute(ctx, "payments", "pr-101", "orders-api", "tid-2")
	_, err = getGammaHTTPRoute(ctx, crdClient, "payments", routeName)
	assert.True(t, apierrors.IsNotFound(err))

	// Deleting an already-deleted route is a clean no-op.
	tm.deleteGammaTunnelRoute(ctx, "payments", "pr-101", "orders-api", "tid-2")
}

func TestTunnelManager_GammaHTTPRoute_Guards(t *testing.T) {
	ctx := context.Background()

	t.Run("fail-closed for disallowed namespace", func(t *testing.T) {
		crdClient := newGammaTestCRDClient()
		tm := NewTunnelManagerWithConfig(TunnelManagerConfig{
			CRDClient:               crdClient,
			CreatePerTunnelServices: ptr.To(false),
			EnableGammaTunnels:      true,
			AllowedNamespaces:       []string{"allowed-ns"},
		})

		err := tm.reconcileGammaTunnelRoute(ctx, "forbidden-ns", "pr-1", "api", "tid-1", "")
		require.Error(t, err)
		assert.Equal(t, connect.CodePermissionDenied, connect.CodeOf(err))

		_, getErr := getGammaHTTPRoute(ctx, crdClient, "forbidden-ns", gammaTunnelRouteName("pr-1", "api"))
		assert.True(t, apierrors.IsNotFound(getErr))
	})

	t.Run("no-op when EnableGammaTunnels is false", func(t *testing.T) {
		crdClient := newGammaTestCRDClient()
		tm := NewTunnelManagerWithConfig(TunnelManagerConfig{
			CRDClient:               crdClient,
			CreatePerTunnelServices: ptr.To(false),
			EnableGammaTunnels:      false,
		})

		require.NoError(t, tm.reconcileGammaTunnelRoute(ctx, "default", "pr-1", "api", "tid-1", ""))
		_, getErr := getGammaHTTPRoute(ctx, crdClient, "default", gammaTunnelRouteName("pr-1", "api"))
		assert.True(t, apierrors.IsNotFound(getErr))
	})

	t.Run("no-op when CreatePerTunnelServices is true", func(t *testing.T) {
		crdClient := newGammaTestCRDClient()
		tm := NewTunnelManagerWithConfig(TunnelManagerConfig{
			CRDClient:               crdClient,
			CreatePerTunnelServices: ptr.To(true),
			EnableGammaTunnels:      true,
		})

		require.NoError(t, tm.reconcileGammaTunnelRoute(ctx, "default", "pr-1", "api", "tid-1", ""))
		_, getErr := getGammaHTTPRoute(ctx, crdClient, "default", gammaTunnelRouteName("pr-1", "api"))
		assert.True(t, apierrors.IsNotFound(getErr))
	})

	t.Run("refuses to overwrite or delete unmanaged HTTPRoute", func(t *testing.T) {
		crdClient := newGammaTestCRDClient()
		unmanaged := &unstructured.Unstructured{}
		unmanaged.SetAPIVersion(gammaRouteAPIVersion)
		unmanaged.SetKind(gammaRouteKind)
		unmanaged.SetNamespace("default")
		unmanaged.SetName(gammaTunnelRouteName("pr-1", "api"))
		unmanaged.SetLabels(map[string]string{"app": "manual"})
		require.NoError(t, crdClient.Create(ctx, unmanaged))

		tm := NewTunnelManagerWithConfig(TunnelManagerConfig{
			CRDClient:               crdClient,
			CreatePerTunnelServices: ptr.To(false),
			EnableGammaTunnels:      true,
		})

		err := tm.reconcileGammaTunnelRoute(ctx, "default", "pr-1", "api", "tid-1", "")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "unmanaged HTTPRoute")

		tm.deleteGammaTunnelRoute(ctx, "default", "pr-1", "api", "tid-1")
		_, getErr := getGammaHTTPRoute(ctx, crdClient, "default", gammaTunnelRouteName("pr-1", "api"))
		assert.NoError(t, getErr)
	})
}

func TestTunnelManager_GammaHTTPRoute_LifecycleDisconnectAndIdleReap(t *testing.T) {
	t.Run("created on connect and deleted on disconnect", func(t *testing.T) {
		fix := setupTunnelTestFixtureWithConfig(t, func(cfg *TunnelManagerConfig) {
			cfg.CreatePerTunnelServices = ptr.To(false)
			cfg.EnableGammaTunnels = true
			cfg.TunnelProxyServiceName = "diverge-tunnel-proxy"
			cfg.TunnelProxyNamespace = "diverge-system"
			cfg.TunnelProxyPort = 8081
		}, nil, nil)

		streamCtx, streamCancel := context.WithCancel(context.Background())
		stream := fix.client.Tunnel(streamCtx)
		require.NoError(t, stream.Send(&pb.TunnelServiceTunnelRequest{
			Payload: &pb.TunnelServiceTunnelRequest_Register{
				Register: &pb.TunnelRegister{
					PreviewId:       "pr-gamma-dc",
					Namespace:       "default",
					Service:         "billing",
					Port:            8080,
					ProtocolVersion: 2,
				},
			},
		}))

		readyMsg, err := stream.Receive()
		require.NoError(t, err)
		require.NotNil(t, readyMsg.GetReady())

		routeName := gammaTunnelRouteName("pr-gamma-dc", "billing")
		route, err := getGammaHTTPRoute(context.Background(), fix.tm.crdClient, "default", routeName)
		require.NoError(t, err)
		assert.Equal(t, readyMsg.GetReady().TunnelId, route.GetAnnotations()[gammaTunnelIDAnnotation])

		_ = stream.CloseRequest()
		_ = stream.CloseResponse()
		streamCancel()
		require.Eventually(t, func() bool {
			_, getErr := getGammaHTTPRoute(context.Background(), fix.tm.crdClient, "default", routeName)
			return apierrors.IsNotFound(getErr)
		}, 3*time.Second, 20*time.Millisecond)
	})

	t.Run("deleted on heartbeat idle reap", func(t *testing.T) {
		fix := setupTunnelTestFixtureWithConfig(t, func(cfg *TunnelManagerConfig) {
			cfg.CreatePerTunnelServices = ptr.To(false)
			cfg.EnableGammaTunnels = true
			cfg.TunnelProxyServiceName = "diverge-tunnel-proxy"
			cfg.TunnelProxyNamespace = "diverge-system"
			cfg.TunnelProxyPort = 8081
		}, nil, func(_ *http.Request) *auth.UserInfo {
			return &auth.UserInfo{Username: "tester"}
		})
		fix.tm.heartbeatInterval = 25 * time.Millisecond
		fix.tm.heartbeatTimeout = 60 * time.Millisecond

		streamCtx, streamCancel := context.WithCancel(context.Background())
		stream := fix.client.Tunnel(streamCtx)
		defer func() {
			_ = stream.CloseRequest()
			_ = stream.CloseResponse()
			streamCancel()
		}()
		require.NoError(t, stream.Send(&pb.TunnelServiceTunnelRequest{
			Payload: &pb.TunnelServiceTunnelRequest_Register{
				Register: &pb.TunnelRegister{
					PreviewId:       "pr-gamma-reap",
					Namespace:       "default",
					Service:         "ledger",
					Port:            8080,
					ProtocolVersion: 2,
				},
			},
		}))

		readyMsg, err := stream.Receive()
		require.NoError(t, err)
		require.NotNil(t, readyMsg.GetReady())

		routeName := gammaTunnelRouteName("pr-gamma-reap", "ledger")
		_, err = getGammaHTTPRoute(context.Background(), fix.tm.crdClient, "default", routeName)
		require.NoError(t, err)

		// Do not reply with Pong; server must reap on heartbeat timeout and delete the HTTPRoute.
		require.Eventually(t, func() bool {
			_, getErr := getGammaHTTPRoute(context.Background(), fix.tm.crdClient, "default", routeName)
			return apierrors.IsNotFound(getErr)
		}, 3*time.Second, 20*time.Millisecond)
	})
}
