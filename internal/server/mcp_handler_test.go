package server

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/durationpb"
	authorizationv1 "k8s.io/api/authorization/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	fakek8s "k8s.io/client-go/kubernetes/fake"
	coretesting "k8s.io/client-go/testing"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	pb "github.com/divergedev/diverge/api/gen/diverge/v1alpha1"
	"github.com/divergedev/diverge/api/gen/diverge/v1alpha1/divergev1alpha1connect"
	"github.com/divergedev/diverge/api/v1alpha1"
	"github.com/divergedev/diverge/internal/server/auth"
)

type mcpTestEnv struct {
	scheme    *runtime.Scheme
	client    client.Client
	k8sClient *fakek8s.Clientset
	tunnelMgr *TunnelManager
	handler   *MCPHandler
}

func newMCPTestEnv(t *testing.T, objs ...client.Object) *mcpTestEnv {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, v1alpha1.AddToScheme(scheme))
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, batchv1.AddToScheme(scheme))

	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).Build()
	k8s := fakek8s.NewSimpleClientset()
	k8s.PrependReactor("create", "subjectaccessreviews", func(action coretesting.Action) (bool, runtime.Object, error) {
		sar := action.(coretesting.CreateAction).GetObject().(*authorizationv1.SubjectAccessReview)
		sar.Status.Allowed = true
		return true, sar, nil
	})

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	audit := NewAuditLogger(logger)
	limiter := NewStreamLimiter(50, 20)
	envSvc := NewEnvironmentService(c, k8s, nil, nil, limiter, logger, audit)
	pgSvc := NewPreviewGroupService(c, k8s, nil, limiter, logger, audit)
	taskSvc := NewAgentTaskService(c, k8s, nil, limiter, logger, audit)
	tm := NewTunnelManagerWithConfig(TunnelManagerConfig{
		CRDClient:   c,
		K8sClient:   k8s,
		Logger:      logger,
		AuditLogger: audit,
	})
	h := NewMCPHandler(MCPHandlerConfig{
		Client:      c,
		K8sClient:   k8s,
		EnvService:  envSvc,
		PGService:   pgSvc,
		TaskService: taskSvc,
		TunnelMgr:   tm,
		Logger:      logger,
		AuditLogger: audit,
		Version:     "test-1.0",
	})
	return &mcpTestEnv{
		scheme:    scheme,
		client:    c,
		k8sClient: k8s,
		tunnelMgr: tm,
		handler:   h,
	}
}

func doMCPRequest(t *testing.T, handler http.Handler, user *auth.UserInfo, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if user != nil {
		req = req.WithContext(auth.ContextWithUserInfo(req.Context(), user))
	}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec
}

func callMCPTool(t *testing.T, handler http.Handler, user *auth.UserInfo, name string, args map[string]any) (mcpToolResult, map[string]any) {
	t.Helper()
	payload := map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      name,
			"arguments": args,
		},
	}
	b, err := json.Marshal(payload)
	require.NoError(t, err)
	rec := doMCPRequest(t, handler, user, string(b))
	require.Equal(t, http.StatusOK, rec.Code)

	var rpcResp struct {
		JSONRPC string        `json:"jsonrpc"`
		Result  mcpToolResult `json:"result"`
		Error   *jsonRPCError `json:"error"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &rpcResp))
	require.Nil(t, rpcResp.Error, "unexpected JSON-RPC error: %+v", rpcResp.Error)
	require.Len(t, rpcResp.Result.Content, 1)

	var parsed map[string]any
	require.NoError(t, json.Unmarshal([]byte(rpcResp.Result.Content[0].Text), &parsed))
	return rpcResp.Result, parsed
}

func TestMCPHandler_AuthFailClosed(t *testing.T) {
	env := newMCPTestEnv(t)

	// Direct MCPHandler invocation without principal returns 401.
	rec := doMCPRequest(t, env.handler, nil, `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)
	assert.Equal(t, http.StatusUnauthorized, rec.Code)

	// Expired principal returns 401.
	expired := &auth.UserInfo{Username: "alice", ExpiresAt: time.Now().Add(-time.Minute)}
	recExpired := doMCPRequest(t, env.handler, expired, `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)
	assert.Equal(t, http.StatusUnauthorized, recExpired.Code)

	// Empty username returns 401.
	recEmpty := doMCPRequest(t, env.handler, &auth.UserInfo{Username: "   "}, `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)
	assert.Equal(t, http.StatusUnauthorized, recEmpty.Code)

	// Wired into NewServeMux, /mcp is also fail-closed without principal.
	mux, _ := NewServeMux(ServeMuxConfig{Client: env.client, K8sClient: env.k8sClient})
	recMux := doMCPRequest(t, mux, nil, `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)
	assert.Equal(t, http.StatusUnauthorized, recMux.Code)
}

func TestMCPHandler_InitializeAndToolsListExactSix(t *testing.T) {
	env := newMCPTestEnv(t)
	user := &auth.UserInfo{Username: "alice"}

	// initialize
	recInit := doMCPRequest(t, env.handler, user, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`)
	require.Equal(t, http.StatusOK, recInit.Code)
	var initResp struct {
		Result struct {
			ProtocolVersion string `json:"protocolVersion"`
			ServerInfo      struct {
				Name    string `json:"name"`
				Version string `json:"version"`
			} `json:"serverInfo"`
		} `json:"result"`
	}
	require.NoError(t, json.Unmarshal(recInit.Body.Bytes(), &initResp))
	assert.Equal(t, "2025-06-18", initResp.Result.ProtocolVersion)
	assert.Equal(t, "diverge-mcp", initResp.Result.ServerInfo.Name)
	assert.Equal(t, "test-1.0", initResp.Result.ServerInfo.Version)

	// notifications/initialized
	recNotif := doMCPRequest(t, env.handler, user, `{"jsonrpc":"2.0","method":"notifications/initialized"}`)
	assert.Equal(t, http.StatusAccepted, recNotif.Code)
	assert.Empty(t, recNotif.Body.String())

	// tools/list returns exactly 6 curated tools
	recList := doMCPRequest(t, env.handler, user, `{"jsonrpc":"2.0","id":2,"method":"tools/list"}`)
	require.Equal(t, http.StatusOK, recList.Code)
	var listResp struct {
		Result struct {
			Tools []mcpToolDefinition `json:"tools"`
		} `json:"result"`
	}
	require.NoError(t, json.Unmarshal(recList.Body.Bytes(), &listResp))
	require.Len(t, listResp.Result.Tools, 6)

	var names []string
	for _, tool := range listResp.Result.Tools {
		names = append(names, tool.Name)
	}
	assert.Equal(t, []string{
		"diverge_create_preview",
		"diverge_get_preview_status",
		"diverge_tail_logs",
		"diverge_run_verification",
		"diverge_list_tunnels",
		"diverge_extend_or_delete_preview",
	}, names)

	// GET is rejected with 405 Method Not Allowed.
	reqGet := httptest.NewRequest(http.MethodGet, "/mcp", nil)
	reqGet = reqGet.WithContext(auth.ContextWithUserInfo(reqGet.Context(), user))
	recGet := httptest.NewRecorder()
	env.handler.ServeHTTP(recGet, reqGet)
	assert.Equal(t, http.StatusMethodNotAllowed, recGet.Code)
	assert.Equal(t, http.MethodPost, recGet.Header().Get("Allow"))
}

func TestMCPHandler_CreatePreviewPoliciesAndQuota(t *testing.T) {
	now := metav1.Now()
	alice := &auth.UserInfo{Username: "alice"}
	bob := &auth.UserInfo{Username: "bob"}
	aliceHash := mcpCallerHash("alice")

	// Seed one deleting and one failed MCP preview for alice — neither should count against quota.
	deletingEnv := &v1alpha1.Environment{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "old-deleting",
			Namespace:         "default",
			DeletionTimestamp: &now,
			Finalizers:        []string{"divergedev.com/test"},
			Labels: map[string]string{
				MCPLabelCreatedVia: MCPCreatedViaValue,
				MCPLabelCaller:     aliceHash,
			},
		},
	}
	failedEnv := &v1alpha1.Environment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "old-failed",
			Namespace: "default",
			Labels: map[string]string{
				MCPLabelCreatedVia: MCPCreatedViaValue,
				MCPLabelCaller:     aliceHash,
			},
		},
		Status: v1alpha1.EnvironmentStatus{Phase: "Failed"},
	}

	env := newMCPTestEnv(t, deletingEnv, failedEnv)

	// 1. ttl: 24h rejected
	resTTL, bodyTTL := callMCPTool(t, env.handler, alice, "diverge_create_preview", map[string]any{
		"name":      "too-long",
		"namespace": "default",
		"ttl":       "24h",
	})
	assert.True(t, resTTL.IsError)
	assert.Equal(t, "invalid_ttl", bodyTTL["error"])

	// 2. nested environment.spec.lifecycle.ttl: 24h also rejected
	resNestedTTL, bodyNestedTTL := callMCPTool(t, env.handler, alice, "diverge_create_preview", map[string]any{
		"name":      "too-long-nested",
		"namespace": "default",
		"environment": map[string]any{
			"spec": map[string]any{
				"lifecycle": map[string]any{
					"ttl": "86400s",
				},
			},
		},
	})
	assert.True(t, resNestedTTL.IsError)
	assert.Equal(t, "invalid_ttl", bodyNestedTTL["error"])

	// 3. First valid preview succeeds and overwrites forged provenance labels/owner.
	res1, body1 := callMCPTool(t, env.handler, alice, "diverge_create_preview", map[string]any{
		"name":      "alice-env-1",
		"namespace": "default",
		"ttl":       "3h",
		"environment": map[string]any{
			"labels": map[string]string{
				MCPLabelCreatedVia: "forged",
				MCPLabelCaller:     "forged",
			},
			"annotations": map[string]string{
				MCPAnnotationOwner: "mallory",
			},
		},
	})
	require.False(t, res1.IsError, "unexpected error: %v", body1)
	assert.Equal(t, aliceHash, body1["caller"])
	assert.Equal(t, MCPCreatedViaValue, body1["createdVia"])

	var stored v1alpha1.Environment
	require.NoError(t, env.client.Get(context.Background(), client.ObjectKey{Name: "alice-env-1", Namespace: "default"}, &stored))
	assert.Equal(t, MCPCreatedViaValue, stored.Labels[MCPLabelCreatedVia])
	assert.Equal(t, aliceHash, stored.Labels[MCPLabelCaller])
	assert.Equal(t, "alice", stored.Annotations[MCPAnnotationOwner])
	require.NotNil(t, stored.Spec.Lifecycle.TTL)
	assert.Equal(t, 3*time.Hour, stored.Spec.Lifecycle.TTL.Duration)

	// 4. Second valid preview succeeds.
	res2, body2 := callMCPTool(t, env.handler, alice, "diverge_create_preview", map[string]any{
		"name":      "alice-env-2",
		"namespace": "default",
		"ttl":       "4h",
	})
	require.False(t, res2.IsError, "unexpected error: %v", body2)

	// 5. Third preview for alice is rejected by max-2 quota.
	res3, body3 := callMCPTool(t, env.handler, alice, "diverge_create_preview", map[string]any{
		"name":      "alice-env-3",
		"namespace": "default",
		"ttl":       "1h",
	})
	assert.True(t, res3.IsError)
	assert.Equal(t, "quota_exceeded", body3["error"])

	// 6. Different caller (bob) has an independent quota.
	resBob, bodyBob := callMCPTool(t, env.handler, bob, "diverge_create_preview", map[string]any{
		"name":      "bob-env-1",
		"namespace": "default",
		"ttl":       "2h",
	})
	require.False(t, resBob.IsError, "unexpected error: %v", bodyBob)
}

func TestMCPHandler_ExtendOrDeleteOwnerBound(t *testing.T) {
	alice := &auth.UserInfo{Username: "alice"}
	bob := &auth.UserInfo{Username: "bob"}
	aliceHash := mcpCallerHash("alice")

	envObj := &v1alpha1.Environment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "alice-env",
			Namespace: "default",
			Labels: map[string]string{
				MCPLabelCreatedVia: MCPCreatedViaValue,
				MCPLabelCaller:     aliceHash,
			},
			Annotations: map[string]string{
				MCPAnnotationOwner: "alice",
			},
		},
		Spec: v1alpha1.EnvironmentSpec{
			Lifecycle: v1alpha1.EnvironmentLifecycle{
				TTL: &metav1.Duration{Duration: 2 * time.Hour},
			},
		},
		Status: v1alpha1.EnvironmentStatus{
			CreatedAt: &metav1.Time{Time: time.Now().Add(-30 * time.Minute)},
			ExpiresAt: &metav1.Time{Time: time.Now().Add(90 * time.Minute)},
		},
	}
	unownedEnv := &v1alpha1.Environment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "unowned-env",
			Namespace: "default",
		},
	}
	env := newMCPTestEnv(t, envObj, unownedEnv)

	// Cross-owner delete rejected.
	resCrossDel, bodyCrossDel := callMCPTool(t, env.handler, bob, "diverge_extend_or_delete_preview", map[string]any{
		"action":    "delete",
		"kind":      "environment",
		"name":      "alice-env",
		"namespace": "default",
	})
	assert.True(t, resCrossDel.IsError)
	assert.Equal(t, "permission_denied", bodyCrossDel["error"])

	// Cross-owner extend rejected.
	resCrossExt, bodyCrossExt := callMCPTool(t, env.handler, bob, "diverge_extend_or_delete_preview", map[string]any{
		"action":    "extend",
		"kind":      "environment",
		"name":      "alice-env",
		"namespace": "default",
		"extend_by": "30m",
	})
	assert.True(t, resCrossExt.IsError)
	assert.Equal(t, "permission_denied", bodyCrossExt["error"])

	// Missing ownership metadata fails closed.
	resUnowned, bodyUnowned := callMCPTool(t, env.handler, alice, "diverge_extend_or_delete_preview", map[string]any{
		"action":    "delete",
		"kind":      "environment",
		"name":      "unowned-env",
		"namespace": "default",
	})
	assert.True(t, resUnowned.IsError)
	assert.Equal(t, "permission_denied", bodyUnowned["error"])

	// Extend > 4h rejected.
	resTooLong, bodyTooLong := callMCPTool(t, env.handler, alice, "diverge_extend_or_delete_preview", map[string]any{
		"action":    "extend",
		"kind":      "environment",
		"name":      "alice-env",
		"namespace": "default",
		"extend_by": "5h",
	})
	assert.True(t, resTooLong.IsError)
	assert.Equal(t, "invalid_extend_by", bodyTooLong["error"])

	// Owner extend pushing remaining TTL past 4h rejected.
	resOverCeiling, bodyOverCeiling := callMCPTool(t, env.handler, alice, "diverge_extend_or_delete_preview", map[string]any{
		"action":    "extend",
		"kind":      "environment",
		"name":      "alice-env",
		"namespace": "default",
		"extend_by": "3h",
	})
	assert.True(t, resOverCeiling.IsError)
	assert.Equal(t, "invalid_extend_by", bodyOverCeiling["error"])

	// Owner extend within 4h ceiling succeeds.
	resExtOK, bodyExtOK := callMCPTool(t, env.handler, alice, "diverge_extend_or_delete_preview", map[string]any{
		"action":    "extend",
		"kind":      "environment",
		"name":      "alice-env",
		"namespace": "default",
		"extend_by": "1h",
	})
	require.False(t, resExtOK.IsError, "unexpected error: %v", bodyExtOK)

	// Owner delete succeeds.
	resDelOK, bodyDelOK := callMCPTool(t, env.handler, alice, "diverge_extend_or_delete_preview", map[string]any{
		"action":    "delete",
		"kind":      "environment",
		"name":      "alice-env",
		"namespace": "default",
	})
	require.False(t, resDelOK.IsError, "unexpected error: %v", bodyDelOK)
	assert.Equal(t, true, bodyDelOK["deleted"])
}

func TestMCPHandler_GetPreviewStatusAndVerification(t *testing.T) {
	alice := &auth.UserInfo{Username: "alice"}
	envObj := &v1alpha1.Environment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "demo",
			Namespace: "default",
		},
		Status: v1alpha1.EnvironmentStatus{
			Phase: "Ready",
		},
	}
	failedJob := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "demo-migration-1",
			Namespace: "default",
			Labels: map[string]string{
				"divergedev.com/environment": "demo",
				"divergedev.com/hook-type":   "migration",
			},
		},
		Status: batchv1.JobStatus{
			Conditions: []batchv1.JobCondition{
				{Type: batchv1.JobFailed, Status: corev1.ConditionTrue, Message: "exit code 1"},
			},
		},
	}
	env := newMCPTestEnv(t, envObj, failedJob)

	// GetPreviewStatus includes environment and hookJobs.
	resStatus, bodyStatus := callMCPTool(t, env.handler, alice, "diverge_get_preview_status", map[string]any{
		"name":      "demo",
		"namespace": "default",
	})
	require.False(t, resStatus.IsError, "unexpected error: %v", bodyStatus)
	assert.Equal(t, "demo", bodyStatus["name"])
	require.NotNil(t, bodyStatus["hookJobs"])

	// Disallowed probe type rejected.
	resDisallowed, bodyDisallowed := callMCPTool(t, env.handler, alice, "diverge_run_verification", map[string]any{
		"probe_type": "arbitrary-shell",
		"name":       "demo",
		"namespace":  "default",
	})
	assert.True(t, resDisallowed.IsError)
	assert.Equal(t, "disallowed_probe_type", bodyDisallowed["error"])

	// Forbidden command/shell arguments rejected even with allowlisted probe type.
	resCmd, bodyCmd := callMCPTool(t, env.handler, alice, "diverge_run_verification", map[string]any{
		"probe_type": "hook-retry",
		"name":       "demo",
		"namespace":  "default",
		"hook_type":  "migration",
		"command":    "id",
	})
	assert.True(t, resCmd.IsError)
	assert.Equal(t, "disallowed_argument", bodyCmd["error"])

	// Allowlisted unimplemented probe (playwright-e2e) returns clear structured error.
	resUnimpl, bodyUnimpl := callMCPTool(t, env.handler, alice, "diverge_run_verification", map[string]any{
		"probe_type": "playwright-e2e",
		"name":       "demo",
		"namespace":  "default",
	})
	assert.True(t, resUnimpl.IsError)
	assert.Equal(t, "probe_runner_unimplemented", bodyUnimpl["error"])
	assert.Equal(t, "playwright-e2e", bodyUnimpl["probeType"])

	// hook-retry succeeds against failed hook job.
	resRetry, bodyRetry := callMCPTool(t, env.handler, alice, "diverge_run_verification", map[string]any{
		"probe_type": "hook-retry",
		"name":       "demo",
		"namespace":  "default",
		"hook_type":  "migration",
	})
	require.False(t, resRetry.IsError, "unexpected error: %v", bodyRetry)
	assert.Equal(t, "triggered", bodyRetry["status"])
}

func TestMCPHandler_VerificationHTTPProbeAndHeisensim(t *testing.T) {
	alice := &auth.UserInfo{Username: "alice"}
	var gotHeader string
	var gotQuery string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotHeader = r.Header.Get("X-Preview-ID")
		gotQuery = r.URL.RawQuery
		if r.URL.Path == "/healthz" {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("ok"))
			return
		}
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte("boom"))
	}))
	defer ts.Close()

	envReady := &v1alpha1.Environment{
		ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: "default"},
		Spec: v1alpha1.EnvironmentSpec{
			Routing: v1alpha1.EnvironmentRouting{
				Mode:        "header",
				HeaderKey:   "X-Preview-ID",
				HeaderValue: "web-pr1",
			},
		},
		Status: v1alpha1.EnvironmentStatus{Phase: "Ready", URL: ts.URL + "?preview=web-pr1"},
	}
	envBadHeader := &v1alpha1.Environment{
		ObjectMeta: metav1.ObjectMeta{Name: "bad-hdr", Namespace: "default"},
		Spec: v1alpha1.EnvironmentSpec{
			Routing: v1alpha1.EnvironmentRouting{Mode: "header"},
		},
		Status: v1alpha1.EnvironmentStatus{Phase: "Ready", URL: ts.URL},
	}
	envNoURL := &v1alpha1.Environment{
		ObjectMeta: metav1.ObjectMeta{Name: "no-url", Namespace: "default"},
		Status:     v1alpha1.EnvironmentStatus{Phase: "Pending"},
	}
	env := newMCPTestEnv(t, envReady, envBadHeader, envNoURL)

	// Default production policy rejects loopback/unlisted status.url (SSRF defense).
	resSSRF, bodySSRF := callMCPTool(t, env.handler, alice, "diverge_run_verification", map[string]any{
		"probe_type": "http-probe",
		"name":       "web",
		"namespace":  "default",
		"path":       "/healthz",
	})
	assert.True(t, resSSRF.IsError)
	assert.Equal(t, "disallowed_target", bodySSRF["error"])

	// Allow only the httptest.Server URL in the test handler to verify probing, header binding, and query preservation.
	env.handler.probeTargetValidator = func(raw string) error {
		if !strings.HasPrefix(raw, ts.URL) {
			return assert.AnError
		}
		return nil
	}

	// http-probe happy path against preview URL with routing header and preserved query string.
	resOK, bodyOK := callMCPTool(t, env.handler, alice, "diverge_run_verification", map[string]any{
		"probe_type": "http-probe",
		"name":       "web",
		"namespace":  "default",
		"path":       "/healthz",
		"requests":   2,
	})
	require.False(t, resOK.IsError, "unexpected error: %v", bodyOK)
	assert.Equal(t, true, bodyOK["passed"])
	assert.Equal(t, float64(2), bodyOK["totalRequests"])
	assert.Equal(t, "web-pr1", gotHeader)
	assert.Equal(t, "preview=web-pr1", gotQuery)

	// Header-routed environment missing header key/value fails closed.
	resNoHdr, bodyNoHdr := callMCPTool(t, env.handler, alice, "diverge_run_verification", map[string]any{
		"probe_type": "http-probe",
		"name":       "bad-hdr",
		"namespace":  "default",
		"path":       "/healthz",
	})
	assert.True(t, resNoHdr.IsError)
	assert.Equal(t, "preview_routing_unresolvable", bodyNoHdr["error"])

	// http-probe SSRF / forbidden url arg and invalid paths rejected (incl. ?, #, %).
	resURL, bodyURL := callMCPTool(t, env.handler, alice, "diverge_run_verification", map[string]any{
		"probe_type": "http-probe",
		"name":       "web",
		"namespace":  "default",
		"url":        "http://169.254.169.254/latest/meta-data",
	})
	assert.True(t, resURL.IsError)
	assert.Equal(t, "disallowed_argument", bodyURL["error"])

	for _, badPath := range []string{"//evil.example/foo", "/../secret", "http://evil.example", "/healthz?x=1", "/a#b", "/a%2Fb"} {
		resBad, bodyBad := callMCPTool(t, env.handler, alice, "diverge_run_verification", map[string]any{
			"probe_type": "http-probe",
			"name":       "web",
			"namespace":  "default",
			"path":       badPath,
		})
		assert.True(t, resBad.IsError, "expected rejection for path %q", badPath)
		assert.Equal(t, "invalid_path", bodyBad["error"])
	}

	// http-probe fails closed when Environment has no preview URL.
	resNoURL, bodyNoURL := callMCPTool(t, env.handler, alice, "diverge_run_verification", map[string]any{
		"probe_type": "http-probe",
		"name":       "no-url",
		"namespace":  "default",
	})
	assert.True(t, resNoURL.IsError)
	assert.Equal(t, "preview_url_unavailable", bodyNoURL["error"])

	// http-probe RBAC denial rejected before probing.
	denyEnv := newMCPTestEnv(t, envReady)
	denyEnv.handler.allowedCRDVerbs = CRDVerbPolicy{
		"get": false,
	}
	resDeny, bodyDeny := callMCPTool(t, denyEnv.handler, alice, "diverge_run_verification", map[string]any{
		"probe_type": "http-probe",
		"name":       "web",
		"namespace":  "default",
		"path":       "/healthz",
	})
	assert.True(t, resDeny.IsError)
	assert.Equal(t, "permission_denied", bodyDeny["error"])

	// heisensim rejects missing metric/sample fields instead of defaulting to zero.
	sloCfg := "min_availability_pct = 99.0\nmax_p99_ms = 250\nmax_consecutive_errors = 0\n"
	resMissingMetrics, bodyMissingMetrics := callMCPTool(t, env.handler, alice, "diverge_run_verification", map[string]any{
		"probe_type":       "heisensim",
		"name":             "web",
		"namespace":        "default",
		"heisensim_config": sloCfg,
		"metrics": map[string]any{
			"availability_pct": 100.0,
		},
	})
	assert.True(t, resMissingMetrics.IsError)
	assert.Equal(t, "invalid_metrics", bodyMissingMetrics["error"])

	resMissingLatency, bodyMissingLatency := callMCPTool(t, env.handler, alice, "diverge_run_verification", map[string]any{
		"probe_type":       "heisensim",
		"name":             "web",
		"namespace":        "default",
		"heisensim_config": sloCfg,
		"samples": []map[string]any{
			{"success": true, "status_code": 200},
		},
	})
	assert.True(t, resMissingLatency.IsError)
	assert.Equal(t, "invalid_samples", bodyMissingLatency["error"])

	// heisensim pass via complete observed metrics.
	resSimPass, bodySimPass := callMCPTool(t, env.handler, alice, "diverge_run_verification", map[string]any{
		"probe_type":       "heisensim",
		"name":             "web",
		"namespace":        "default",
		"heisensim_config": sloCfg,
		"metrics": map[string]any{
			"availability_pct":   99.5,
			"p99_ms":             120,
			"consecutive_errors": 0,
		},
	})
	require.False(t, resSimPass.IsError, "unexpected error: %v", bodySimPass)
	assert.Equal(t, true, bodySimPass["passed"])

	// heisensim SLO breach with DLP redaction in sample error.
	secretToken := "ghp_0123456789abcdefghijklmnopqrstuvwxyz"
	resSimFail, bodySimFail := callMCPTool(t, env.handler, alice, "diverge_run_verification", map[string]any{
		"probe_type":       "heisensim",
		"name":             "web",
		"namespace":        "default",
		"heisensim_config": sloCfg,
		"samples": []map[string]any{
			{"success": false, "status_code": 500, "latency_ms": 400, "error": "token=" + secretToken},
		},
	})
	require.False(t, resSimFail.IsError, "unexpected error: %v", bodySimFail)
	assert.Equal(t, false, bodySimFail["passed"])
	summary, _ := bodySimFail["failureSummary"].(string)
	assert.NotContains(t, summary, secretToken)
	assert.NotEmpty(t, summary)
}

type stubLogEnvService struct {
	divergev1alpha1connect.UnimplementedEnvironmentServiceHandler
	lines []string
}

func (s *stubLogEnvService) StreamLogs(_ context.Context, _ *connect.Request[pb.StreamLogsRequest], stream *connect.ServerStream[pb.StreamLogsResponse]) error {
	for _, line := range s.lines {
		if err := stream.Send(&pb.StreamLogsResponse{
			PodName: "api-pod-0",
			Content: line,
		}); err != nil {
			return err
		}
	}
	return nil
}

type stubLogTaskService struct {
	divergev1alpha1connect.UnimplementedAgentTaskServiceHandler
	chunks [][]byte
}

func (s *stubLogTaskService) StreamTaskLogs(_ context.Context, _ *connect.Request[pb.StreamTaskLogsRequest], stream *connect.ServerStream[pb.StreamTaskLogsResponse]) error {
	for _, ch := range s.chunks {
		if err := stream.Send(&pb.StreamTaskLogsResponse{Chunk: ch}); err != nil {
			return err
		}
	}
	return nil
}

func TestMCPHandler_TailLogsCapAndDLPRedaction(t *testing.T) {
	alice := &auth.UserInfo{Username: "alice"}
	synthToken := "glpat-" + "synthetic_secret_987654"
	synthKey := "-----BEGIN RSA " + "PRIVATE KEY-----\n" + "MIIEow" + "IBAAKCAQEA\n" + "-----END RSA PRIVATE KEY-----"
	filler := strings.Repeat("x", 1024)

	lines := []string{
		"starting app with token=" + synthToken,
		"ssn=" + "123-45-" + "6789 email=user@example.org",
		synthKey,
	}
	// Exceed 64 KiB significantly (approx 90 KiB).
	for range 90 {
		lines = append(lines, filler)
	}

	h := NewMCPHandler(MCPHandlerConfig{
		EnvService:  &stubLogEnvService{lines: lines},
		TaskService: &stubLogTaskService{chunks: [][]byte{[]byte("task password=my-task-secret\n"), []byte(strings.Repeat("y", 70*1024))}},
	})

	// Environment logs capped at 64 KiB and DLP-redacted.
	resEnv, bodyEnv := callMCPTool(t, h, alice, "diverge_tail_logs", map[string]any{
		"kind":      "environment",
		"name":      "demo",
		"namespace": "default",
	})
	require.False(t, resEnv.IsError, "unexpected error: %v", bodyEnv)
	assert.Equal(t, true, bodyEnv["truncated"])
	assert.Equal(t, true, bodyEnv["redacted"])
	logs := bodyEnv["logs"].(string)
	assert.LessOrEqual(t, len(logs), MCPMaxLogBytes)
	assert.NotContains(t, logs, "synthetic_secret_987654")
	assert.NotContains(t, logs, "MIIEowIBAAKCAQEA")
	assert.NotContains(t, logs, "123-45-6789")
	assert.NotContains(t, logs, "user@example.org")
	assert.Contains(t, logs, "[REDACTED:")

	// Task logs capped at 64 KiB and DLP-redacted.
	resTask, bodyTask := callMCPTool(t, h, alice, "diverge_tail_logs", map[string]any{
		"kind":      "task",
		"name":      "task-1",
		"namespace": "default",
	})
	require.False(t, resTask.IsError, "unexpected error: %v", bodyTask)
	assert.Equal(t, true, bodyTask["truncated"])
	assert.Equal(t, true, bodyTask["redacted"])
	taskLogs := bodyTask["logs"].(string)
	assert.LessOrEqual(t, len(taskLogs), MCPMaxLogBytes)
	assert.NotContains(t, taskLogs, "my-task-secret")
	assert.Contains(t, taskLogs, "[REDACTED:secret_value]")
}

type staticTunnelDir struct {
	records []TunnelRecord
}

func (d *staticTunnelDir) Lookup(namespace, previewID, service string) (*TunnelRecord, bool) {
	for i := range d.records {
		r := &d.records[i]
		if r.Namespace == namespace && r.PreviewID == previewID && r.Service == service {
			cp := *r
			return &cp, true
		}
	}
	return nil, false
}

func (d *staticTunnelDir) List(filter TunnelFilter) []TunnelRecord {
	var out []TunnelRecord
	for _, r := range d.records {
		if filter.Namespace != "" && r.Namespace != filter.Namespace {
			continue
		}
		if filter.PreviewID != "" && r.PreviewID != filter.PreviewID {
			continue
		}
		if filter.Service != "" && r.Service != filter.Service {
			continue
		}
		out = append(out, r)
	}
	return out
}

func TestMCPHandler_ListTunnels(t *testing.T) {
	env := newMCPTestEnv(t)
	now := time.Now().UTC()
	env.tunnelMgr.directory = &staticTunnelDir{
		records: []TunnelRecord{
			{
				TunnelID:        "tun-1",
				Namespace:       "default",
				PreviewID:       "pr-42",
				Service:         "api",
				Port:            8080,
				Owner:           "alice",
				HolderPod:       "diverge-server-0",
				StartedAt:       now.Add(-10 * time.Minute),
				ExpiresAt:       now.Add(50 * time.Minute),
				LastHeartbeatAt: now.Add(-12 * time.Second),
				EntryURL:        "https://pr-42.preview.example.com",
			},
			{
				TunnelID:        "tun-2",
				Namespace:       "default",
				PreviewID:       "pr-42",
				Service:         "api",
				Port:            8081,
				Owner:           "bob",
				HolderPod:       "diverge-server-1",
				StartedAt:       now.Add(-5 * time.Minute),
				ExpiresAt:       now.Add(55 * time.Minute),
				LastHeartbeatAt: now.Add(-3 * time.Second),
				EntryURL:        "https://pr-42.preview.example.com",
			},
		},
	}

	res, body := callMCPTool(t, env.handler, &auth.UserInfo{Username: "alice"}, "diverge_list_tunnels", map[string]any{
		"namespace": "default",
	})
	require.False(t, res.IsError, "unexpected error: %v", body)
	assert.Equal(t, float64(2), body["count"])

	rawTunnels := body["tunnels"].([]any)
	require.Len(t, rawTunnels, 2)
	first := rawTunnels[0].(map[string]any)
	assert.Equal(t, "tun-1", first["tunnelId"])
	assert.Equal(t, "diverge-server-0", first["holderPod"])
	assert.NotEmpty(t, first["leaseExpiresAt"])
	assert.Equal(t, true, first["conflict"])
	assert.Equal(t, "https://pr-42.preview.example.com", first["entryUrl"])
	assert.GreaterOrEqual(t, first["idleSeconds"].(float64), float64(10))
}

func TestMCPHandler_ConcurrentCreateQuotaRaceSafe(t *testing.T) {
	env := newMCPTestEnv(t)
	alice := &auth.UserInfo{Username: "alice"}

	var wg sync.WaitGroup
	var mu sync.Mutex
	var succeeded int
	for i := range 5 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			res, _ := callMCPTool(t, env.handler, alice, "diverge_create_preview", map[string]any{
				"name":      "race-env-" + string(rune('a'+idx)),
				"namespace": "default",
				"ttl":       "1h",
			})
			if !res.IsError {
				mu.Lock()
				succeeded++
				mu.Unlock()
			}
		}(i)
	}
	wg.Wait()
	assert.Equal(t, MCPMaxActivePerCaller, succeeded)
}

func TestMCPHandler_CSRFContentTypeAndPing(t *testing.T) {
	env := newMCPTestEnv(t)
	alice := &auth.UserInfo{Username: "alice"}

	req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`))
	req.Header.Set("Content-Type", "text/plain")
	req = req.WithContext(auth.ContextWithUserInfo(req.Context(), alice))
	rr := httptest.NewRecorder()
	env.handler.ServeHTTP(rr, req)
	assert.Equal(t, http.StatusUnsupportedMediaType, rr.Code)

	rrPing := doMCPRequest(t, env.handler, alice, `{"jsonrpc":"2.0","id":42,"method":"ping"}`)
	assert.Equal(t, http.StatusOK, rrPing.Code)
	var resp map[string]any
	require.NoError(t, json.Unmarshal(rrPing.Body.Bytes(), &resp))
	assert.Equal(t, "2.0", resp["jsonrpc"])
	assert.Equal(t, float64(42), resp["id"])
	resMap, ok := resp["result"].(map[string]any)
	require.True(t, ok, "ping must include non-nil result object")
	assert.Empty(t, resMap)
}

func TestMCPHandler_RejectsTTLRenewedAtAndForcesPGOwner(t *testing.T) {
	env := newMCPTestEnv(t)
	alice := &auth.UserInfo{Username: "alice"}

	resEnv, bodyEnv := callMCPTool(t, env.handler, alice, "diverge_create_preview", map[string]any{
		"kind":      "environment",
		"name":      "env-renew-blocked",
		"namespace": "default",
		"ttl":       "2h",
		"environment": map[string]any{
			"annotations": map[string]any{
				"divergedev.com/ttl-renewed-at": "2099-01-01T00:00:00Z",
			},
		},
	})
	assert.True(t, resEnv.IsError)
	assert.Equal(t, "invalid_annotation", bodyEnv["error"])

	resPGBlocked, bodyPGBlocked := callMCPTool(t, env.handler, alice, "diverge_create_preview", map[string]any{
		"kind":      "preview_group",
		"name":      "pg-renew-blocked",
		"namespace": "default",
		"ttl":       "2h",
		"preview_group": map[string]any{
			"annotations": map[string]any{
				"divergedev.com/ttl-renewed-at": "2099-01-01T00:00:00Z",
			},
		},
	})
	assert.True(t, resPGBlocked.IsError)
	assert.Equal(t, "invalid_annotation", bodyPGBlocked["error"])

	// Caller-supplied spec.owner must be overwritten with authenticated username.
	resPG, bodyPG := callMCPTool(t, env.handler, alice, "diverge_create_preview", map[string]any{
		"kind":      "preview_group",
		"name":      "pg-owned-alice",
		"namespace": "default",
		"ttl":       "1h",
		"preview_group": map[string]any{
			"spec": map[string]any{
				"owner": "bob",
			},
		},
	})
	require.False(t, resPG.IsError, "unexpected error: %v", bodyPG)

	var stored v1alpha1.PreviewGroup
	require.NoError(t, env.client.Get(context.Background(), client.ObjectKey{Name: "pg-owned-alice", Namespace: "default"}, &stored))
	assert.Equal(t, "alice", stored.Spec.Owner)
	assert.Equal(t, "alice", stored.Annotations[MCPAnnotationOwner])

	// Alice can delete her created PreviewGroup; Bob cannot.
	resBob, bodyBob := callMCPTool(t, env.handler, &auth.UserInfo{Username: "bob"}, "diverge_extend_or_delete_preview", map[string]any{
		"action":    "delete",
		"kind":      "preview_group",
		"name":      "pg-owned-alice",
		"namespace": "default",
	})
	assert.True(t, resBob.IsError)
	assert.Equal(t, "permission_denied", bodyBob["error"])

	resAlice, bodyAlice := callMCPTool(t, env.handler, alice, "diverge_extend_or_delete_preview", map[string]any{
		"action":    "delete",
		"kind":      "preview_group",
		"name":      "pg-owned-alice",
		"namespace": "default",
	})
	require.False(t, resAlice.IsError, "unexpected error: %v", bodyAlice)
	assert.Equal(t, true, bodyAlice["deleted"])
}

func TestMCPHandler_AnchorTTLCeilingAndUIDPrecondition(t *testing.T) {
	createdAt := metav1.NewTime(time.Now().Add(-90 * time.Minute))
	expiresAt := metav1.NewTime(time.Now().Add(30 * time.Minute))
	aliceEnv := &v1alpha1.Environment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "env-anchor",
			Namespace: "default",
			UID:       "uid-alice-1",
			Annotations: map[string]string{
				MCPAnnotationOwner: "alice",
			},
			Labels: map[string]string{
				MCPLabelCreatedVia: MCPCreatedViaValue,
				MCPLabelCaller:     mcpCallerHash("alice"),
			},
			CreationTimestamp: createdAt,
		},
		Spec: v1alpha1.EnvironmentSpec{
			Lifecycle: v1alpha1.EnvironmentLifecycle{
				TTL: &metav1.Duration{Duration: 2 * time.Hour},
			},
		},
		Status: v1alpha1.EnvironmentStatus{
			CreatedAt: &createdAt,
			ExpiresAt: &expiresAt,
		},
	}
	env := newMCPTestEnv(t, aliceEnv)
	alice := &auth.UserInfo{Username: "alice"}

	// Remaining time is only 30m, so +3h looks <= 4h from now, but anchor->newExpiry is 5h > 4h.
	resExt, bodyExt := callMCPTool(t, env.handler, alice, "diverge_extend_or_delete_preview", map[string]any{
		"action":    "extend",
		"kind":      "environment",
		"name":      "env-anchor",
		"namespace": "default",
		"extend_by": "3h",
	})
	assert.True(t, resExt.IsError)
	assert.Equal(t, "invalid_extend_by", bodyExt["error"])

	// Service-layer ExtendTTL and DeleteEnvironment enforce mcpMutationPolicy UID check.
	policyCtx := withMCPMutationPolicy(context.Background(), mcpMutationPolicy{
		expectedUID:           "uid-different",
		expectedOwnerUsername: "alice",
		expectedCallerHash:    mcpCallerHash("alice"),
		maxTTLFromAnchor:      MCPMaxTTL,
	})
	policyCtx = auth.ContextWithUserInfo(policyCtx, alice)
	_, err := env.handler.envSvc.ExtendTTL(policyCtx, connect.NewRequest(&pb.ExtendTTLRequest{
		Name:      "env-anchor",
		Namespace: "default",
		ExtendBy:  durationpb.New(30 * time.Minute),
	}))
	require.Error(t, err)
	assert.Equal(t, connect.CodeAborted, connect.CodeOf(err))

	_, err = env.handler.envSvc.DeleteEnvironment(policyCtx, connect.NewRequest(&pb.DeleteEnvironmentRequest{
		Name:      "env-anchor",
		Namespace: "default",
	}))
	require.Error(t, err)
	assert.Equal(t, connect.CodeAborted, connect.CodeOf(err))
}
