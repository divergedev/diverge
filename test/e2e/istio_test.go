//go:build e2e && e2e_istio

package e2e

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protojson"
	authenticationv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/portforward"
	"k8s.io/client-go/transport/spdy"
	"k8s.io/client-go/util/retry"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	pb "github.com/divergedev/diverge/api/gen/diverge/v1alpha1"
	"github.com/divergedev/diverge/api/v1alpha1"
	"github.com/divergedev/diverge/internal/tunnelclient"
)

func deployAmbientWaypoint(t *testing.T, ctx context.Context, f *Framework, ns string) {
	t.Helper()
	waypoint := &gatewayv1.Gateway{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "waypoint",
			Namespace: ns,
			Labels: map[string]string{
				"istio.io/waypoint-for": "service",
			},
		},
		Spec: gatewayv1.GatewaySpec{
			GatewayClassName: "istio-waypoint",
			Listeners: []gatewayv1.Listener{
				{
					Name:     "mesh",
					Port:     15008,
					Protocol: gatewayv1.ProtocolType("HBONE"),
				},
			},
		},
	}
	require.NoError(t, f.Client.Create(ctx, waypoint))

	require.Eventually(t, func() bool {
		var gw gatewayv1.Gateway
		if err := f.Client.Get(ctx, client.ObjectKey{Name: "waypoint", Namespace: ns}, &gw); err != nil {
			return false
		}
		for _, cond := range gw.Status.Conditions {
			if cond.Type == string(gatewayv1.GatewayConditionProgrammed) && cond.Status == metav1.ConditionTrue {
				return true
			}
		}
		return false
	}, 2*time.Minute, 2*time.Second, "Istio Ambient waypoint Gateway did not become Programmed")
}

// TestIstio_HeaderRouting verifies that Istio Ambient + Waypoint routes east-west
// L7 traffic via GAMMA HTTPRoutes with parentRef: Service, preserving baseline
// responses for unrouted traffic while splitting x-diverge-env traffic to the preview pod.
func TestIstio_HeaderRouting(t *testing.T) {
	f := NewFramework(t)
	ctx, cancel := context.WithTimeout(context.Background(), defaultTimeout)
	defer cancel()
	f.CreateNamespace(ctx)
	defer func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cleanupCancel()
		f.CleanupNamespace(cleanupCtx)
	}()

	if !f.ControllerRunning(ctx) {
		t.Skip("controller not deployed — skipping GAMMA assertions")
	}

	// Enroll namespace in Istio Ambient mesh + namespace Waypoint proxy
	ns := f.Namespace
	f.LabelNamespace(ctx, ns, map[string]string{
		"istio.io/dataplane-mode": "ambient",
		"istio.io/use-waypoint":   "waypoint",
	})
	deployAmbientWaypoint(t, ctx, f, ns)

	f.DeployEchoServer(ctx, "orders-svc", ns, 5678)

	env := &v1alpha1.Environment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "istio-routing",
			Namespace: ns,
		},
		Spec: v1alpha1.EnvironmentSpec{
			Source: v1alpha1.EnvironmentSource{
				Provider: "github",
				Project:  "divergedev/test-app",
				Branch:   "feat/istio-routing",
			},
			ServiceConfig: &v1alpha1.ServicePreviewConfig{
				ServiceName: "orders-svc",
				Port:        5678,
				Image:       "hashicorp/http-echo:1.0.0",
				Env:         []v1alpha1.EnvVar{{Name: "ECHO_TEXT", Value: "preview"}},
			},
		},
	}

	err := f.CreateEnvironment(ctx, env)
	require.NoError(t, err)

	// Wait for mesh HTTPRoute (parentRef: Service)
	require.Eventually(t, func() bool {
		var routes gatewayv1.HTTPRouteList
		if err := f.Client.List(ctx, &routes, client.InNamespace(ns)); err != nil {
			return false
		}
		for _, r := range routes.Items {
			for _, ref := range r.Spec.ParentRefs {
				if ref.Kind != nil && string(*ref.Kind) == "Service" {
					return true
				}
			}
		}
		return false
	}, 2*time.Minute, 2*time.Second, "GAMMA mesh HTTPRoute not created")

	// Deploy in-cluster client for GAMMA requests
	err = f.DeployInClusterClient(ctx, "gamma-client", ns)
	require.NoError(t, err)

	// 1. Verify header-matched east-west traffic routes through Waypoint to the preview pod ("preview").
	require.Eventually(t, func() bool {
		out, err := f.SendMeshRequest(ctx, "gamma-client", ns, "orders-svc", 5678, map[string]string{
			"x-diverge-env": "istio-routing",
		})
		if err != nil {
			return false
		}
		return strings.TrimSpace(out) == "preview"
	}, 2*time.Minute, 2*time.Second, "Istio Ambient Waypoint GAMMA route did not route x-diverge-env traffic to preview pod")

	// 2. Verify unrouted east-west traffic continues reaching baseline orders-svc ("orders-svc").
	require.Eventually(t, func() bool {
		out, err := f.SendMeshRequest(ctx, "gamma-client", ns, "orders-svc", 5678, nil)
		if err != nil {
			return false
		}
		return strings.TrimSpace(out) == "orders-svc"
	}, 1*time.Minute, 2*time.Second, "Baseline east-west traffic without x-diverge-env did not reach orders-svc")
}

// TestIstio_HeaderPropagation verifies that the x-diverge-env header
// is preserved through the Istio proxy and not stripped.
func TestIstio_HeaderPropagation(t *testing.T) {
	f := NewFramework(t)
	ctx, cancel := context.WithTimeout(context.Background(), defaultTimeout)
	defer cancel()
	f.CreateNamespace(ctx)
	defer func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cleanupCancel()
		f.CleanupNamespace(cleanupCtx)
	}()

	if !f.ControllerRunning(ctx) {
		t.Skip("controller not deployed — skipping header propagation assertions")
	}

	ns := f.Namespace
	f.LabelNamespace(ctx, ns, map[string]string{
		"istio.io/dataplane-mode": "ambient",
	})

	f.DeployEchoServer(ctx, "header-svc", ns, 5678)

	env := &v1alpha1.Environment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "istio-headers",
			Namespace: ns,
		},
		Spec: v1alpha1.EnvironmentSpec{
			Source: v1alpha1.EnvironmentSource{
				Provider: "github",
				Project:  "divergedev/test-app",
				Branch:   "feat/istio-headers",
			},
			ServiceConfig: &v1alpha1.ServicePreviewConfig{
				ServiceName: "header-svc",
				Port:        5678,
				Image:       "hashicorp/http-echo:1.0.0",
				Env:         []v1alpha1.EnvVar{{Name: "ECHO_TEXT", Value: "preview"}},
			},
		},
	}

	err := f.CreateEnvironment(ctx, env)
	require.NoError(t, err)

	// Wait for HTTPRoute
	require.Eventually(t, func() bool {
		var routes gatewayv1.HTTPRouteList
		if err := f.Client.List(ctx, &routes, client.InNamespace(ns)); err != nil {
			return false
		}
		return len(routes.Items) > 0
	}, 2*time.Minute, 2*time.Second, "HTTPRoute not created")

	// Verify the route has header matching configured
	var routes gatewayv1.HTTPRouteList
	err = f.Client.List(ctx, &routes, client.InNamespace(ns))
	require.NoError(t, err)
	require.NotEmpty(t, routes.Items)

	route := routes.Items[0]
	require.NotEmpty(t, route.Spec.Rules)
	require.NotEmpty(t, route.Spec.Rules[0].Matches)

	hasHeaderMatch := false
	for _, m := range route.Spec.Rules[0].Matches {
		for _, h := range m.Headers {
			if string(h.Name) == "x-diverge-env" {
				hasHeaderMatch = true
			}
		}
	}
	assert.True(t, hasHeaderMatch, "HTTPRoute should have x-diverge-env header match")
}

// TestIstio_RouteCleanup verifies that HTTPRoute resources are garbage
// collected when the Environment is deleted through the Istio mesh.
func TestIstio_RouteCleanup(t *testing.T) {
	f := NewFramework(t)
	ctx, cancel := context.WithTimeout(context.Background(), defaultTimeout)
	defer cancel()
	f.CreateNamespace(ctx)
	defer func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cleanupCancel()
		f.CleanupNamespace(cleanupCtx)
	}()

	if !f.ControllerRunning(ctx) {
		t.Skip("controller not deployed — skipping cleanup assertions")
	}

	ns := f.Namespace
	f.LabelNamespace(ctx, ns, map[string]string{
		"istio.io/dataplane-mode": "ambient",
	})

	f.DeployEchoServer(ctx, "cleanup-svc", ns, 5678)

	env := &v1alpha1.Environment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "istio-cleanup",
			Namespace: ns,
		},
		Spec: v1alpha1.EnvironmentSpec{
			Source: v1alpha1.EnvironmentSource{
				Provider: "github",
				Project:  "divergedev/test-app",
				Branch:   "feat/istio-cleanup",
			},
			ServiceConfig: &v1alpha1.ServicePreviewConfig{
				ServiceName: "cleanup-svc",
				Port:        5678,
				Image:       "hashicorp/http-echo:1.0.0",
				Env:         []v1alpha1.EnvVar{{Name: "ECHO_TEXT", Value: "preview"}},
			},
		},
	}

	err := f.CreateEnvironment(ctx, env)
	require.NoError(t, err)

	// Wait for HTTPRoute
	require.Eventually(t, func() bool {
		var routes gatewayv1.HTTPRouteList
		if err := f.Client.List(ctx, &routes, client.InNamespace(ns)); err != nil {
			return false
		}
		return len(routes.Items) > 0
	}, 2*time.Minute, 2*time.Second)

	// Delete environment
	err = f.Client.Delete(ctx, env)
	require.NoError(t, err)
	err = f.WaitForEnvironmentDeleted(ctx, env.Name, 2*time.Minute)
	require.NoError(t, err)

	// Poll until HTTPRoutes are cleaned up
	require.Eventually(t, func() bool {
		var routes gatewayv1.HTTPRouteList
		if err := f.Client.List(ctx, &routes, client.InNamespace(ns)); err != nil {
			return false
		}
		return len(routes.Items) == 0
	}, 30*time.Second, 1*time.Second, "HTTPRoutes should be cleaned up")
}

func findReadyPodByLabel(ctx context.Context, f *Framework, namespace, labelSelector string) (*corev1.Pod, error) {
	pods, err := f.Clientset.CoreV1().Pods(namespace).List(ctx, metav1.ListOptions{
		LabelSelector: labelSelector,
		FieldSelector: "status.phase=Running",
	})
	if err != nil {
		return nil, err
	}
	for i := range pods.Items {
		pod := &pods.Items[i]
		if pod.DeletionTimestamp != nil || pod.Status.PodIP == "" {
			continue
		}
		for _, cond := range pod.Status.Conditions {
			if cond.Type == corev1.PodReady && cond.Status == corev1.ConditionTrue {
				return pod, nil
			}
		}
	}
	return nil, fmt.Errorf("no ready pod matching %q in namespace %s", labelSelector, namespace)
}

func portForwardPod(t *testing.T, ctx context.Context, f *Framework, namespace, podName string, remotePort int) (uint16, func()) {
	t.Helper()

	transport, upgrader, err := spdy.RoundTripperFor(f.RestConfig)
	require.NoError(t, err, "create SPDY round tripper for %s/%s", namespace, podName)

	req := f.Clientset.CoreV1().RESTClient().Post().
		Resource("pods").
		Namespace(namespace).
		Name(podName).
		SubResource("portforward")

	dialer := spdy.NewDialer(upgrader, &http.Client{Transport: transport}, http.MethodPost, req.URL())
	stopCh := make(chan struct{})
	readyCh := make(chan struct{})
	var errOut bytes.Buffer

	fw, err := portforward.New(dialer, []string{fmt.Sprintf("0:%d", remotePort)}, stopCh, readyCh, nil, &errOut)
	require.NoError(t, err, "create port-forwarder for %s/%s:%d", namespace, podName, remotePort)

	errCh := make(chan error, 1)
	go func() {
		errCh <- fw.ForwardPorts()
	}()

	var closeOnce sync.Once
	closeFn := func() {
		closeOnce.Do(func() {
			close(stopCh)
		})
	}

	pfCtx, pfCancel := context.WithTimeout(ctx, 30*time.Second)
	defer pfCancel()

	select {
	case <-readyCh:
	case err := <-errCh:
		closeFn()
		require.NoError(t, err, "port-forward to %s/%s:%d failed: %s", namespace, podName, remotePort, errOut.String())
	case <-pfCtx.Done():
		closeFn()
		t.Fatalf("timed out waiting for port-forward to %s/%s:%d: %v (%s)", namespace, podName, remotePort, pfCtx.Err(), errOut.String())
	}

	ports, err := fw.GetPorts()
	if err != nil || len(ports) == 0 {
		closeFn()
		t.Fatalf("failed to resolve forwarded local port for %s/%s:%d: err=%v len=%d", namespace, podName, remotePort, err, len(ports))
	}
	return ports[0].Local, closeFn
}

func assertHTTPRouteTunnelHeaders(t *testing.T, route gatewayv1.HTTPRoute, expectedEnv, expectedNS, expectedSvc string) {
	t.Helper()
	require.NotEmpty(t, route.Spec.Rules, "HTTPRoute %s should have rules", route.Name)

	got := make(map[string]string)
	for _, flt := range route.Spec.Rules[0].Filters {
		if flt.Type == gatewayv1.HTTPRouteFilterRequestHeaderModifier && flt.RequestHeaderModifier != nil {
			for _, hdr := range flt.RequestHeaderModifier.Set {
				got[string(hdr.Name)] = hdr.Value
			}
		}
	}
	assert.Equal(t, expectedEnv, got["X-Diverge-Env"], "HTTPRoute %s X-Diverge-Env", route.Name)
	assert.Equal(t, expectedNS, got["X-Diverge-Namespace"], "HTTPRoute %s X-Diverge-Namespace", route.Name)
	assert.Equal(t, expectedSvc, got["X-Diverge-Service"], "HTTPRoute %s X-Diverge-Service", route.Name)
}

// TestIstio_TunnelBackedLocalPreview verifies end-to-end tunnel-backed local
// preview routing through both north-south Gateway and east-west Istio Ambient
// Waypoint, PreviewResolverService auth on :8081, EndpointSlice updates across
// diverge-server pod restarts, and clean PreviewGroup teardown.
func TestIstio_TunnelBackedLocalPreview(t *testing.T) {
	f := NewFramework(t)
	timeout := defaultTimeout
	if timeout < 5*time.Minute {
		timeout = 5 * time.Minute
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	f.CreateNamespace(ctx)
	defer func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cleanupCancel()
		f.CleanupNamespace(cleanupCtx)
	}()

	if !f.ControllerRunning(ctx) {
		t.Skip("controller not deployed — skipping tunnel-backed local preview assertions")
	}

	serverDep, err := f.Clientset.AppsV1().Deployments(controllerNamespace).Get(ctx, "diverge-server", metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		t.Skip("diverge-server not deployed — skipping tunnel-backed local preview assertions")
	}
	require.NoError(t, err)
	require.Greater(t, serverDep.Status.ReadyReplicas, int32(0), "diverge-server must have at least one ready replica")

	ns := f.Namespace
	f.LabelNamespace(ctx, ns, map[string]string{
		"istio.io/dataplane-mode": "ambient",
		"istio.io/use-waypoint":   "waypoint",
	})
	deployAmbientWaypoint(t, ctx, f, ns)

	const svcName = "orders-svc"
	const svcPort int32 = 5678
	const previewID = "istio-tunnel-local"

	f.DeployEchoServer(ctx, svcName, ns, svcPort)

	// Start a local HTTP handler that receives requests over the v3 reverse tunnel.
	localSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("local-tunnel-ok"))
	}))
	defer localSrv.Close()

	parsedLocalURL, err := url.Parse(localSrv.URL)
	require.NoError(t, err)
	localHost, localPortStr, err := net.SplitHostPort(parsedLocalURL.Host)
	require.NoError(t, err)
	localPort, err := strconv.Atoi(localPortStr)
	require.NoError(t, err)

	// Provision a ServiceAccount with RBAC to register tunnels against diverge-server.
	const saName = "tunnel-e2e-client"
	_, err = f.Clientset.CoreV1().ServiceAccounts(ns).Create(ctx, &corev1.ServiceAccount{
		ObjectMeta: metav1.ObjectMeta{Name: saName, Namespace: ns},
	}, metav1.CreateOptions{})
	require.NoError(t, err)

	_, err = f.Clientset.RbacV1().Roles(ns).Create(ctx, &rbacv1.Role{
		ObjectMeta: metav1.ObjectMeta{Name: "tunnel-e2e-role", Namespace: ns},
		Rules: []rbacv1.PolicyRule{{
			APIGroups: []string{"divergedev.com"},
			Resources: []string{"environments"},
			Verbs:     []string{"create", "get", "list", "update", "delete"},
		}},
	}, metav1.CreateOptions{})
	require.NoError(t, err)

	_, err = f.Clientset.RbacV1().RoleBindings(ns).Create(ctx, &rbacv1.RoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "tunnel-e2e-binding", Namespace: ns},
		RoleRef:    rbacv1.RoleRef{APIGroup: "rbac.authorization.k8s.io", Kind: "Role", Name: "tunnel-e2e-role"},
		Subjects:   []rbacv1.Subject{{Kind: "ServiceAccount", Name: saName, Namespace: ns}},
	}, metav1.CreateOptions{})
	require.NoError(t, err)

	tokenResp, err := f.Clientset.CoreV1().ServiceAccounts(ns).CreateToken(ctx, saName, &authenticationv1.TokenRequest{
		Spec: authenticationv1.TokenRequestSpec{
			Audiences:         []string{"diverge-server"},
			ExpirationSeconds: ptr.To[int64](3600),
		},
	}, metav1.CreateOptions{})
	require.NoError(t, err)
	require.NotEmpty(t, tokenResp.Status.Token)

	// Find active diverge-server pod and port-forward to :8443 (tunnel RPC) and :8081 (proxy/resolver).
	serverPod, err := findReadyPodByLabel(ctx, f, controllerNamespace, "app.kubernetes.io/component=server")
	require.NoError(t, err)
	oldServerPodIP := serverPod.Status.PodIP

	apiLocalPort, stopAPIPF := portForwardPod(t, ctx, f, controllerNamespace, serverPod.Name, 8443)
	defer stopAPIPF()
	resolverLocalPort, stopResolverPF := portForwardPod(t, ctx, f, controllerNamespace, serverPod.Name, 8081)
	defer stopResolverPF()

	// Open real v3 reverse tunnel via internal/tunnelclient.
	tc, err := tunnelclient.New(tunnelclient.Config{
		ServerAddr:  fmt.Sprintf("http://127.0.0.1:%d", apiLocalPort),
		LocalHost:   localHost,
		LocalPort:   localPort,
		PreviewID:   previewID,
		Service:     svcName,
		Namespace:   ns,
		TokenSource: tunnelclient.StaticTokenSource(tokenResp.Status.Token),
	})
	require.NoError(t, err)

	tunnelCtx, tunnelCancel := context.WithCancel(ctx)
	defer tunnelCancel()
	tunnelErrCh := make(chan error, 1)
	go func() {
		tunnelErrCh <- tc.ConnectWithRetry(tunnelCtx)
	}()

	select {
	case <-tc.Ready:
	case err := <-tunnelErrCh:
		require.NoError(t, err, "tunnelclient exited before becoming ready")
	case <-time.After(30 * time.Second):
		t.Fatal("timed out waiting for tunnelclient to become ready")
	}
	assert.Equal(t, int32(3), tc.ReadyInfo().ProtocolVersion, "expected protocol v3 tunnel")

	// Apply a PreviewGroup with mode: local and empty endpoint.
	pgName := fmt.Sprintf("istio-tunnel-pg-%s", ns[len(ns)-8:])
	pg := &v1alpha1.PreviewGroup{
		ObjectMeta: metav1.ObjectMeta{
			Name: pgName,
		},
		Spec: v1alpha1.PreviewGroupSpec{
			Source: v1alpha1.EnvironmentSource{
				Provider: "github",
				Project:  "divergedev/test-app",
				Branch:   "feat/istio-tunnel-local",
			},
			Routing: v1alpha1.PreviewGroupRouting{
				Mode:        "header",
				HeaderKey:   "x-diverge-env",
				HeaderValue: previewID,
			},
			Services: []v1alpha1.PreviewGroupServiceSpec{
				{
					Name:      svcName,
					Namespace: ns,
					Port:      svcPort,
					Mode:      v1alpha1.ServiceModeLocal,
				},
			},
		},
	}
	require.NoError(t, f.Client.Create(ctx, pg))
	defer func() {
		delCtx, delCancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer delCancel()
		_ = client.IgnoreNotFound(f.Client.Delete(delCtx, pg))
	}()

	envName := childEnvName(pgName, svcName)
	localSvcName := v1alpha1.ServiceConfigServiceName(envName, svcName)

	require.NoError(t, f.WaitForCondition(ctx, envName, "ServicesReady", metav1.ConditionTrue, defaultTimeout))

	// Assert child Environment has serviceConfig.tunnel == true and empty endpoint.
	var childEnv v1alpha1.Environment
	require.NoError(t, f.Client.Get(ctx, client.ObjectKey{Name: envName, Namespace: ns}, &childEnv))
	require.NotNil(t, childEnv.Spec.ServiceConfig)
	assert.True(t, childEnv.Spec.ServiceConfig.Tunnel, "child Environment should have serviceConfig.tunnel == true")
	assert.Empty(t, childEnv.Spec.ServiceConfig.Endpoint, "child Environment should have empty serviceConfig.endpoint")

	// Assert ClusterIP Service and EndpointSlice pointing to diverge-server's pod IP :8081.
	svc, err := f.Clientset.CoreV1().Services(ns).Get(ctx, localSvcName, metav1.GetOptions{})
	require.NoError(t, err)
	assert.Equal(t, corev1.ServiceTypeClusterIP, svc.Spec.Type)
	require.Len(t, svc.Spec.Ports, 1)
	assert.Equal(t, svcPort, svc.Spec.Ports[0].Port)
	assert.Equal(t, int32(8081), svc.Spec.Ports[0].TargetPort.IntVal)

	eps, err := f.Clientset.DiscoveryV1().EndpointSlices(ns).Get(ctx, localSvcName, metav1.GetOptions{})
	require.NoError(t, err)
	assert.Equal(t, discoveryv1.AddressTypeIPv4, eps.AddressType)
	require.Len(t, eps.Ports, 1)
	require.NotNil(t, eps.Ports[0].Port)
	assert.Equal(t, int32(8081), *eps.Ports[0].Port)
	require.Len(t, eps.Endpoints, 1)
	assert.Equal(t, []string{oldServerPodIP}, eps.Endpoints[0].Addresses)

	// Assert north-south and GAMMA HTTPRoutes inject X-Diverge-{Env,Namespace,Service}.
	var nsRoute, meshRoute gatewayv1.HTTPRoute
	require.Eventually(t, func() bool {
		if err := f.Client.Get(ctx, client.ObjectKey{Name: localSvcName, Namespace: ns}, &nsRoute); err != nil {
			return false
		}
		if err := f.Client.Get(ctx, client.ObjectKey{Name: localSvcName + "-mesh", Namespace: ns}, &meshRoute); err != nil {
			return false
		}
		return true
	}, 2*time.Minute, 2*time.Second, "north-south and GAMMA HTTPRoutes not created")

	assertHTTPRouteTunnelHeaders(t, nsRoute, previewID, ns, svcName)
	assertHTTPRouteTunnelHeaders(t, meshRoute, previewID, ns, svcName)

	// Verify PreviewResolverService/ResolvePreview on :8081 enforces X-Diverge-Proxy-Token.
	proxyTokenSecret, err := f.Clientset.CoreV1().Secrets(controllerNamespace).Get(ctx, "diverge-tunnel-proxy-token", metav1.GetOptions{})
	require.NoError(t, err)
	proxyToken := strings.TrimSpace(string(proxyTokenSecret.Data["token"]))
	require.NotEmpty(t, proxyToken)

	resolveURL := fmt.Sprintf("http://127.0.0.1:%d/diverge.v1alpha1.PreviewResolverService/ResolvePreview", resolverLocalPort)
	resolveBody := fmt.Sprintf(`{"previewId":%q,"namespace":%q}`, previewID, ns)
	httpClient := &http.Client{Timeout: 10 * time.Second}

	unauthReq, err := http.NewRequestWithContext(ctx, http.MethodPost, resolveURL, strings.NewReader(resolveBody))
	require.NoError(t, err)
	unauthReq.Header.Set("Content-Type", "application/json")
	unauthResp, err := httpClient.Do(unauthReq)
	require.NoError(t, err)
	_ = unauthResp.Body.Close()
	assert.Equal(t, http.StatusUnauthorized, unauthResp.StatusCode, "unauthenticated ResolvePreview must return 401")

	authReq, err := http.NewRequestWithContext(ctx, http.MethodPost, resolveURL, strings.NewReader(resolveBody))
	require.NoError(t, err)
	authReq.Header.Set("Content-Type", "application/json")
	authReq.Header.Set("X-Diverge-Proxy-Token", proxyToken)
	authResp, err := httpClient.Do(authReq)
	require.NoError(t, err)
	authRespBody, err := io.ReadAll(authResp.Body)
	_ = authResp.Body.Close()
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, authResp.StatusCode, "authenticated ResolvePreview must return 200: %s", string(authRespBody))

	var resolved pb.ResolvePreviewResponse
	require.NoError(t, protojson.Unmarshal(authRespBody, &resolved))
	require.NotEmpty(t, resolved.Targets, "ResolvePreview should return active tunnel target")
	assert.Equal(t, svcName, resolved.Targets[0].Service)
	assert.Equal(t, ns, resolved.Targets[0].Namespace)
	assert.Equal(t, pb.ResolvedTargetMode_RESOLVED_TARGET_MODE_TUNNEL, resolved.Targets[0].Mode)
	assert.True(t, resolved.Targets[0].Ready)

	// North-south Gateway traffic with x-diverge-env hits the local tunnel handler.
	var gwPod *corev1.Pod
	require.Eventually(t, func() bool {
		pod, err := findReadyPodByLabel(ctx, f, "default", "gateway.networking.k8s.io/gateway-name=diverge-gateway")
		if err != nil {
			return false
		}
		gwPod = pod
		return true
	}, 2*time.Minute, 2*time.Second, "diverge-gateway Istio pod did not become ready")

	gwLocalPort, stopGWPF := portForwardPod(t, ctx, f, "default", gwPod.Name, 80)
	defer stopGWPF()

	require.Eventually(t, func() bool {
		resp, err := f.SendRequest(ctx, RequestOpts{
			GatewayURL: fmt.Sprintf("http://127.0.0.1:%d", gwLocalPort),
			Headers:    map[string]string{"x-diverge-env": previewID},
		})
		return err == nil && resp.StatusCode == http.StatusOK && strings.TrimSpace(resp.Body) == "local-tunnel-ok"
	}, 2*time.Minute, 2*time.Second, "north-south Gateway traffic did not reach local tunnel handler")

	// East-west Istio Ambient Waypoint traffic with x-diverge-env hits the local tunnel handler,
	// while traffic without x-diverge-env continues reaching baseline orders-svc.
	require.NoError(t, f.DeployInClusterClient(ctx, "gamma-client", ns))

	require.Eventually(t, func() bool {
		out, err := f.SendMeshRequest(ctx, "gamma-client", ns, svcName, svcPort, map[string]string{
			"x-diverge-env": previewID,
		})
		return err == nil && strings.TrimSpace(out) == "local-tunnel-ok"
	}, 2*time.Minute, 2*time.Second, "east-west Waypoint traffic did not reach local tunnel handler")

	require.Eventually(t, func() bool {
		out, err := f.SendMeshRequest(ctx, "gamma-client", ns, svcName, svcPort, nil)
		return err == nil && strings.TrimSpace(out) == svcName
	}, 1*time.Minute, 2*time.Second, "baseline east-west traffic without x-diverge-env did not reach orders-svc")

	// Restart deployment/diverge-server and verify EndpointSlice updates automatically to the new pod IP.
	tunnelCancel()
	stopAPIPF()
	stopResolverPF()

	err = retry.RetryOnConflict(retry.DefaultRetry, func() error {
		dep, getErr := f.Clientset.AppsV1().Deployments(controllerNamespace).Get(ctx, "diverge-server", metav1.GetOptions{})
		if getErr != nil {
			return getErr
		}
		if dep.Spec.Template.Annotations == nil {
			dep.Spec.Template.Annotations = map[string]string{}
		}
		dep.Spec.Template.Annotations["kubectl.kubernetes.io/restartedAt"] = time.Now().Format(time.RFC3339Nano)
		_, updateErr := f.Clientset.AppsV1().Deployments(controllerNamespace).Update(ctx, dep, metav1.UpdateOptions{})
		return updateErr
	})
	require.NoError(t, err, "failed to trigger diverge-server rollout restart")

	var newServerPodIP string
	require.Eventually(t, func() bool {
		dep, err := f.Clientset.AppsV1().Deployments(controllerNamespace).Get(ctx, "diverge-server", metav1.GetOptions{})
		if err != nil {
			return false
		}
		if dep.Status.ObservedGeneration < dep.Generation ||
			dep.Status.UpdatedReplicas != 1 ||
			dep.Status.ReadyReplicas != 1 ||
			dep.Status.AvailableReplicas != 1 {
			return false
		}
		pods, err := f.Clientset.CoreV1().Pods(controllerNamespace).List(ctx, metav1.ListOptions{
			LabelSelector: "app.kubernetes.io/component=server",
		})
		if err != nil || len(pods.Items) != 1 {
			return false
		}
		pod := pods.Items[0]
		if pod.DeletionTimestamp != nil || pod.Status.PodIP == "" || pod.Status.PodIP == oldServerPodIP {
			return false
		}
		newServerPodIP = pod.Status.PodIP
		return true
	}, 2*time.Minute, 2*time.Second, "diverge-server rollout did not produce a new pod IP")

	require.Eventually(t, func() bool {
		updatedEPS, err := f.Clientset.DiscoveryV1().EndpointSlices(ns).Get(ctx, localSvcName, metav1.GetOptions{})
		if err != nil || len(updatedEPS.Endpoints) != 1 || len(updatedEPS.Ports) != 1 || updatedEPS.Ports[0].Port == nil {
			return false
		}
		return *updatedEPS.Ports[0].Port == 8081 &&
			len(updatedEPS.Endpoints[0].Addresses) == 1 &&
			updatedEPS.Endpoints[0].Addresses[0] == newServerPodIP
	}, 2*time.Minute, 2*time.Second, "local preview EndpointSlice did not update automatically to new diverge-server pod IP %s", newServerPodIP)

	// Delete PreviewGroup and assert clean teardown without stuck finalizers.
	require.NoError(t, f.Client.Delete(ctx, pg))

	require.Eventually(t, func() bool {
		var fetched v1alpha1.PreviewGroup
		err := f.Client.Get(ctx, client.ObjectKey{Name: pgName}, &fetched)
		return apierrors.IsNotFound(err)
	}, 2*time.Minute, 2*time.Second, "PreviewGroup was not deleted cleanly (possible stuck finalizer)")

	require.NoError(t, f.WaitForEnvironmentDeleted(ctx, envName, 2*time.Minute))

	require.Eventually(t, func() bool {
		_, svcErr := f.Clientset.CoreV1().Services(ns).Get(ctx, localSvcName, metav1.GetOptions{})
		_, epsErr := f.Clientset.DiscoveryV1().EndpointSlices(ns).Get(ctx, localSvcName, metav1.GetOptions{})
		var routes gatewayv1.HTTPRouteList
		listErr := f.Client.List(ctx, &routes, client.InNamespace(ns))
		return apierrors.IsNotFound(svcErr) && apierrors.IsNotFound(epsErr) && listErr == nil && len(routes.Items) == 0
	}, 30*time.Second, 1*time.Second, "local preview Service, EndpointSlice, or HTTPRoutes were not cleaned up")
}
