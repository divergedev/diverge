package server

import (
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestTunnelProxy(t *testing.T) {
	fx := setupTunnelTestFixture(t)
	srv := NewTunnelProxyServer(fx.tm, 18081, slog.Default())
	require.NotNil(t, srv)
	assert.Equal(t, ":18081", srv.Addr)
	assert.NotNil(t, srv.Handler)
	assert.Equal(t, 10*time.Second, srv.ReadHeaderTimeout)
	assert.Zero(t, srv.ReadTimeout, "ReadTimeout must be unset so long-lived uploads/streams are not aborted")
	assert.Zero(t, srv.WriteTimeout, "WriteTimeout must be unset so SSE/streaming responses are not killed at 60s")
	assert.Equal(t, 120*time.Second, srv.IdleTimeout)
	require.NotNil(t, srv.Protocols)
	assert.True(t, srv.Protocols.HTTP1())
	assert.True(t, srv.Protocols.UnencryptedHTTP2())
}

func TestTunnelProxy_OptionalAuthToken(t *testing.T) {
	tm := NewTunnelManagerWithConfig(TunnelManagerConfig{
		ProxyAuthToken: "secret-proxy-token",
	})
	srv := NewTunnelProxyServer(tm, 18081, slog.Default())

	// Missing token -> 401
	reqMissing := httptest.NewRequest(http.MethodGet, "/", nil)
	reqMissing.Header.Set("X-Diverge-Env", "demo")
	recMissing := httptest.NewRecorder()
	srv.Handler.ServeHTTP(recMissing, reqMissing)
	assert.Equal(t, http.StatusUnauthorized, recMissing.Code)

	// Wrong token -> 401
	reqWrong := httptest.NewRequest(http.MethodGet, "/", nil)
	reqWrong.Header.Set("X-Diverge-Env", "demo")
	reqWrong.Header.Set("X-Diverge-Proxy-Token", "wrong")
	recWrong := httptest.NewRecorder()
	srv.Handler.ServeHTTP(recWrong, reqWrong)
	assert.Equal(t, http.StatusUnauthorized, recWrong.Code)

	// Valid token passes auth middleware and strips token before hitting handler -> reaches 502 (no active tunnel)
	reqValid := httptest.NewRequest(http.MethodGet, "/", nil)
	reqValid.Header.Set("X-Diverge-Env", "demo")
	reqValid.Header.Set("X-Diverge-Proxy-Token", "secret-proxy-token")
	recValid := httptest.NewRecorder()
	srv.Handler.ServeHTTP(recValid, reqValid)
	assert.Equal(t, http.StatusBadGateway, recValid.Code)
	assert.Empty(t, reqValid.Header.Get("X-Diverge-Proxy-Token"), "X-Diverge-Proxy-Token must be stripped before proxying")

	// Duplicate X-Diverge-Proxy-Token headers must be rejected even if the first matches.
	reqDup := httptest.NewRequest(http.MethodGet, "/", nil)
	reqDup.Header.Set("X-Diverge-Env", "demo")
	reqDup.Header.Add("X-Diverge-Proxy-Token", "secret-proxy-token")
	reqDup.Header.Add("X-Diverge-Proxy-Token", "attacker-extra")
	recDup := httptest.NewRecorder()
	srv.Handler.ServeHTTP(recDup, reqDup)
	assert.Equal(t, http.StatusUnauthorized, recDup.Code)

	// Whitespace-padded configured token is trimmed; whitespace-only disables middleware.
	tmTrim := NewTunnelManagerWithConfig(TunnelManagerConfig{
		ProxyAuthToken: "  secret-proxy-token\n",
	})
	srvTrim := NewTunnelProxyServer(tmTrim, 18081, slog.Default())
	reqTrim := httptest.NewRequest(http.MethodGet, "/", nil)
	reqTrim.Header.Set("X-Diverge-Env", "demo")
	reqTrim.Header.Set("X-Diverge-Proxy-Token", "secret-proxy-token")
	recTrim := httptest.NewRecorder()
	srvTrim.Handler.ServeHTTP(recTrim, reqTrim)
	assert.Equal(t, http.StatusBadGateway, recTrim.Code)

	tmBlank := NewTunnelManagerWithConfig(TunnelManagerConfig{
		ProxyAuthToken: "   \n",
	})
	srvBlank := NewTunnelProxyServer(tmBlank, 18081, slog.Default())
	reqBlank := httptest.NewRequest(http.MethodGet, "/", nil)
	reqBlank.Header.Set("X-Diverge-Env", "demo")
	recBlank := httptest.NewRecorder()
	srvBlank.Handler.ServeHTTP(recBlank, reqBlank)
	assert.Equal(t, http.StatusBadGateway, recBlank.Code)
}

func TestTunnelProxy_ResolverPathConfusionBlockedByRoutingIntent(t *testing.T) {
	tm := NewTunnelManagerWithConfig(TunnelManagerConfig{
		ProxyServiceAddr: "diverge-tunnel-proxy.diverge-system.svc.cluster.local:8081",
	})
	srv := NewTunnelProxyServer(tm, 18081, slog.Default())

	resolverPath := "/diverge.v1alpha1.PreviewResolverService/ResolvePreview"

	// 1. Proxied request with X-Diverge-Env to resolver path must go to tunnel proxy (502), never ResolvePreview (200).
	reqHeader := httptest.NewRequest(http.MethodPost, resolverPath, strings.NewReader(`{"previewId":"pr-1"}`))
	reqHeader.Header.Set("Content-Type", "application/json")
	reqHeader.Header.Set("X-Diverge-Env", "pr-1")
	recHeader := httptest.NewRecorder()
	srv.Handler.ServeHTTP(recHeader, reqHeader)
	assert.Equal(t, http.StatusBadGateway, recHeader.Code)

	// 2. Per-tunnel diverge-tunnel-* Host must go to tunnel proxy (502), never ResolvePreview.
	reqTunnelHost := httptest.NewRequest(http.MethodPost, resolverPath, strings.NewReader(`{"previewId":"pr-1"}`))
	reqTunnelHost.Header.Set("Content-Type", "application/json")
	reqTunnelHost.Host = "diverge-tunnel-pr-1.default.svc.cluster.local:8081"
	recTunnelHost := httptest.NewRecorder()
	srv.Handler.ServeHTTP(recTunnelHost, reqTunnelHost)
	assert.Equal(t, http.StatusBadGateway, recTunnelHost.Code)

	// 3. Per-tunnel diverge-tsvc-* Host must go to tunnel proxy (502), never ResolvePreview.
	reqTsvcHost := httptest.NewRequest(http.MethodPost, resolverPath, strings.NewReader(`{"previewId":"pr-1"}`))
	reqTsvcHost.Header.Set("Content-Type", "application/json")
	reqTsvcHost.Host = "diverge-tsvc-pr-1-api-12345678.default.svc.cluster.local:8081"
	recTsvcHost := httptest.NewRecorder()
	srv.Handler.ServeHTTP(recTsvcHost, reqTsvcHost)
	assert.Equal(t, http.StatusBadGateway, recTsvcHost.Code)

	// 4. Control-plane request to central proxy Host without X-Diverge-* headers invokes ResolvePreview (200).
	reqControl := httptest.NewRequest(http.MethodPost, resolverPath, strings.NewReader(`{"previewId":"pr-1"}`))
	reqControl.Header.Set("Content-Type", "application/json")
	reqControl.Host = "diverge-tunnel-proxy.diverge-system.svc.cluster.local:8081"
	recControl := httptest.NewRecorder()
	srv.Handler.ServeHTTP(recControl, reqControl)
	assert.Equal(t, http.StatusOK, recControl.Code)
}

func TestTunnelProxy_AuthTokenResolverOnly(t *testing.T) {
	tm := NewTunnelManagerWithConfig(TunnelManagerConfig{
		ProxyAuthToken:        "secret-proxy-token",
		ProxyAuthResolverOnly: true,
		ProxyServiceAddr:      "diverge-tunnel-proxy.diverge-system.svc.cluster.local:8081",
	})
	srv := NewTunnelProxyServer(tm, 18081, slog.Default())
	resolverPath := "/diverge.v1alpha1.PreviewResolverService/ResolvePreview"

	// 1. Data-plane request with X-Diverge-Env and NO token reaches proxy (502, no active tunnel), not 401.
	reqDataNoTok := httptest.NewRequest(http.MethodGet, "/", nil)
	reqDataNoTok.Header.Set("X-Diverge-Env", "demo")
	recDataNoTok := httptest.NewRecorder()
	srv.Handler.ServeHTTP(recDataNoTok, reqDataNoTok)
	assert.Equal(t, http.StatusBadGateway, recDataNoTok.Code)

	// 2. Data-plane request carrying X-Diverge-Proxy-Token strips the secret before proxying.
	reqDataWithTok := httptest.NewRequest(http.MethodGet, "/", nil)
	reqDataWithTok.Header.Set("X-Diverge-Env", "demo")
	reqDataWithTok.Header.Set("X-Diverge-Proxy-Token", "secret-proxy-token")
	recDataWithTok := httptest.NewRecorder()
	srv.Handler.ServeHTTP(recDataWithTok, reqDataWithTok)
	assert.Equal(t, http.StatusBadGateway, recDataWithTok.Code)
	assert.Empty(t, reqDataWithTok.Header.Get("X-Diverge-Proxy-Token"))

	// 3. PreviewResolverService without token -> 401 Unauthorized.
	reqResNoTok := httptest.NewRequest(http.MethodPost, resolverPath, strings.NewReader(`{"previewId":"pr-1"}`))
	reqResNoTok.Header.Set("Content-Type", "application/json")
	recResNoTok := httptest.NewRecorder()
	srv.Handler.ServeHTTP(recResNoTok, reqResNoTok)
	assert.Equal(t, http.StatusUnauthorized, recResNoTok.Code)

	// 4. PreviewResolverService with wrong or duplicate token -> 401 Unauthorized.
	reqResWrong := httptest.NewRequest(http.MethodPost, resolverPath, strings.NewReader(`{"previewId":"pr-1"}`))
	reqResWrong.Header.Set("Content-Type", "application/json")
	reqResWrong.Header.Set("X-Diverge-Proxy-Token", "wrong")
	recResWrong := httptest.NewRecorder()
	srv.Handler.ServeHTTP(recResWrong, reqResWrong)
	assert.Equal(t, http.StatusUnauthorized, recResWrong.Code)

	reqResDup := httptest.NewRequest(http.MethodPost, resolverPath, strings.NewReader(`{"previewId":"pr-1"}`))
	reqResDup.Header.Set("Content-Type", "application/json")
	reqResDup.Header.Add("X-Diverge-Proxy-Token", "secret-proxy-token")
	reqResDup.Header.Add("X-Diverge-Proxy-Token", "extra")
	recResDup := httptest.NewRecorder()
	srv.Handler.ServeHTTP(recResDup, reqResDup)
	assert.Equal(t, http.StatusUnauthorized, recResDup.Code)

	// 5. PreviewResolverService with valid token -> 200 OK and header stripped.
	reqResValid := httptest.NewRequest(http.MethodPost, resolverPath, strings.NewReader(`{"previewId":"pr-1"}`))
	reqResValid.Header.Set("Content-Type", "application/json")
	reqResValid.Header.Set("X-Diverge-Proxy-Token", "secret-proxy-token")
	recResValid := httptest.NewRecorder()
	srv.Handler.ServeHTTP(recResValid, reqResValid)
	assert.Equal(t, http.StatusOK, recResValid.Code)
	assert.Empty(t, reqResValid.Header.Get("X-Diverge-Proxy-Token"))

	// 6. Path-confusion/traversal attempts without token never invoke PreviewResolverService (never 200).
	for _, p := range []string{
		"//diverge.v1alpha1.PreviewResolverService/ResolvePreview",
		"/foo/../diverge.v1alpha1.PreviewResolverService/ResolvePreview",
	} {
		reqTraversal := httptest.NewRequest(http.MethodPost, p, strings.NewReader(`{"previewId":"pr-1"}`))
		reqTraversal.Header.Set("Content-Type", "application/json")
		recTraversal := httptest.NewRecorder()
		srv.Handler.ServeHTTP(recTraversal, reqTraversal)
		assert.NotEqual(t, http.StatusOK, recTraversal.Code, "path %q must never bypass resolver auth", p)
		assert.True(t, recTraversal.Code == http.StatusUnauthorized ||
			recTraversal.Code == http.StatusMovedPermanently ||
			recTraversal.Code == http.StatusTemporaryRedirect ||
			recTraversal.Code == http.StatusPermanentRedirect,
			"unexpected status %d for traversal path %q", recTraversal.Code, p)
	}

	// 7. Resolver path WITH X-Diverge-Env routing intent and no token -> tunnel proxy (502), never ResolvePreview.
	reqIntent := httptest.NewRequest(http.MethodPost, resolverPath, strings.NewReader(`{"previewId":"pr-1"}`))
	reqIntent.Header.Set("Content-Type", "application/json")
	reqIntent.Header.Set("X-Diverge-Env", "pr-1")
	recIntent := httptest.NewRecorder()
	srv.Handler.ServeHTTP(recIntent, reqIntent)
	assert.Equal(t, http.StatusBadGateway, recIntent.Code)
}

func TestTunnelProxy_DedicatedResolverPort(t *testing.T) {
	tm := NewTunnelManagerWithConfig(TunnelManagerConfig{
		ProxyAuthToken:        "secret-proxy-token",
		ProxyAuthResolverOnly: true,
		DedicatedResolverPort: true,
		ProxyServiceAddr:      "diverge-tunnel-proxy.diverge-system.svc.cluster.local:8081",
	})

	proxySrv := NewTunnelProxyServer(tm, 18081, slog.Default())
	resolverSrv := NewResolverServer(tm, 18082, slog.Default())
	require.NotNil(t, resolverSrv)
	assert.Equal(t, ":18082", resolverSrv.Addr)
	require.NotNil(t, resolverSrv.Protocols)
	assert.True(t, resolverSrv.Protocols.HTTP1())
	assert.True(t, resolverSrv.Protocols.UnencryptedHTTP2())

	resolverPath := "/diverge.v1alpha1.PreviewResolverService/ResolvePreview"

	// 1. :8081 must NEVER serve PreviewResolverService when DedicatedResolverPort is true,
	// even with central proxy Host or plain Host and valid token.
	reqProxyResolver := httptest.NewRequest(http.MethodPost, resolverPath, strings.NewReader(`{"previewId":"pr-1"}`))
	reqProxyResolver.Header.Set("Content-Type", "application/json")
	reqProxyResolver.Header.Set("X-Diverge-Proxy-Token", "secret-proxy-token")
	reqProxyResolver.Host = "diverge-tunnel-proxy.diverge-system.svc.cluster.local:8081"
	recProxyResolver := httptest.NewRecorder()
	proxySrv.Handler.ServeHTTP(recProxyResolver, reqProxyResolver)
	assert.Equal(t, http.StatusBadGateway, recProxyResolver.Code)

	reqProxyResolverPlain := httptest.NewRequest(http.MethodPost, resolverPath, strings.NewReader(`{"previewId":"pr-1"}`))
	reqProxyResolverPlain.Header.Set("Content-Type", "application/json")
	reqProxyResolverPlain.Header.Set("X-Diverge-Proxy-Token", "secret-proxy-token")
	reqProxyResolverPlain.Host = "localhost:8081"
	recProxyResolverPlain := httptest.NewRecorder()
	proxySrv.Handler.ServeHTTP(recProxyResolverPlain, reqProxyResolverPlain)
	assert.Equal(t, http.StatusBadRequest, recProxyResolverPlain.Code)

	// 2. :8081 still serves data-plane tunnel proxy requests (502 when no active tunnel).
	reqProxyData := httptest.NewRequest(http.MethodGet, "/", nil)
	reqProxyData.Header.Set("X-Diverge-Env", "demo")
	recProxyData := httptest.NewRecorder()
	proxySrv.Handler.ServeHTTP(recProxyData, reqProxyData)
	assert.Equal(t, http.StatusBadGateway, recProxyData.Code)

	// 3. Dedicated resolver server rejects missing/wrong/duplicate X-Diverge-Proxy-Token with 401.
	reqResNoTok := httptest.NewRequest(http.MethodPost, resolverPath, strings.NewReader(`{"previewId":"pr-1"}`))
	reqResNoTok.Header.Set("Content-Type", "application/json")
	recResNoTok := httptest.NewRecorder()
	resolverSrv.Handler.ServeHTTP(recResNoTok, reqResNoTok)
	assert.Equal(t, http.StatusUnauthorized, recResNoTok.Code)

	reqResWrong := httptest.NewRequest(http.MethodPost, resolverPath, strings.NewReader(`{"previewId":"pr-1"}`))
	reqResWrong.Header.Set("Content-Type", "application/json")
	reqResWrong.Header.Set("X-Diverge-Proxy-Token", "wrong")
	recResWrong := httptest.NewRecorder()
	resolverSrv.Handler.ServeHTTP(recResWrong, reqResWrong)
	assert.Equal(t, http.StatusUnauthorized, recResWrong.Code)

	reqResDup := httptest.NewRequest(http.MethodPost, resolverPath, strings.NewReader(`{"previewId":"pr-1"}`))
	reqResDup.Header.Set("Content-Type", "application/json")
	reqResDup.Header.Add("X-Diverge-Proxy-Token", "secret-proxy-token")
	reqResDup.Header.Add("X-Diverge-Proxy-Token", "extra")
	recResDup := httptest.NewRecorder()
	resolverSrv.Handler.ServeHTTP(recResDup, reqResDup)
	assert.Equal(t, http.StatusUnauthorized, recResDup.Code)

	// 4. Dedicated resolver server accepts valid token, strips it, and serves ResolvePreview (200).
	reqResValid := httptest.NewRequest(http.MethodPost, resolverPath, strings.NewReader(`{"previewId":"pr-1"}`))
	reqResValid.Header.Set("Content-Type", "application/json")
	reqResValid.Header.Set("X-Diverge-Proxy-Token", "secret-proxy-token")
	recResValid := httptest.NewRecorder()
	resolverSrv.Handler.ServeHTTP(recResValid, reqResValid)
	assert.Equal(t, http.StatusOK, recResValid.Code)
	assert.Empty(t, reqResValid.Header.Get("X-Diverge-Proxy-Token"))

	// 5. Dedicated resolver server does NOT proxy data-plane requests (returns 404).
	reqResData := httptest.NewRequest(http.MethodGet, "/hello", nil)
	reqResData.Header.Set("X-Diverge-Env", "demo")
	reqResData.Header.Set("X-Diverge-Proxy-Token", "secret-proxy-token")
	recResData := httptest.NewRecorder()
	resolverSrv.Handler.ServeHTTP(recResData, reqResData)
	assert.Equal(t, http.StatusNotFound, recResData.Code)

	// 6. Dedicated resolver server without ProxyAuthToken serves ResolvePreview unauthenticated.
	tmOpen := NewTunnelManagerWithConfig(TunnelManagerConfig{
		DedicatedResolverPort: true,
	})
	resolverOpen := NewResolverServer(tmOpen, 18083, slog.Default())
	reqOpen := httptest.NewRequest(http.MethodPost, resolverPath, strings.NewReader(`{"previewId":"pr-1"}`))
	reqOpen.Header.Set("Content-Type", "application/json")
	recOpen := httptest.NewRecorder()
	resolverOpen.Handler.ServeHTTP(recOpen, reqOpen)
	assert.Equal(t, http.StatusOK, recOpen.Code)

	// 7. Nil TunnelManager returns 503 on dedicated resolver server.
	resolverNil := NewResolverServer(nil, 18084, slog.Default())
	reqNil := httptest.NewRequest(http.MethodPost, resolverPath, strings.NewReader(`{"previewId":"pr-1"}`))
	recNil := httptest.NewRecorder()
	resolverNil.Handler.ServeHTTP(recNil, reqNil)
	assert.Equal(t, http.StatusServiceUnavailable, recNil.Code)
}
