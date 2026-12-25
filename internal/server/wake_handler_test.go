package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/divergedev/diverge/api/v1alpha1"
	"github.com/divergedev/diverge/internal/metrics"
	"github.com/divergedev/diverge/internal/previewgroup"
	"k8s.io/apimachinery/pkg/types"
)

type wakeCountingClient struct {
	client.Client
	updateCalls atomic.Int64
	updateErrFn func() error
	onUpdate    func(obj client.Object)
}

func (c *wakeCountingClient) Update(ctx context.Context, obj client.Object, opts ...client.UpdateOption) error {
	c.updateCalls.Add(1)
	if c.updateErrFn != nil {
		if err := c.updateErrFn(); err != nil {
			return err
		}
	}
	if c.onUpdate != nil {
		c.onUpdate(obj)
	}
	return c.Client.Update(ctx, obj, opts...)
}

func newWakeTestScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, v1alpha1.AddToScheme(scheme))
	require.NoError(t, corev1.AddToScheme(scheme))
	return scheme
}

func newWakeTestEnv(ns, name string, hibernated bool, annotations map[string]string) *v1alpha1.Environment {
	ann := make(map[string]string, len(annotations)+1)
	for k, v := range annotations {
		ann[k] = v
	}
	if hibernated {
		ann[metrics.AnnotationHibernated] = "true"
	}
	return &v1alpha1.Environment{
		ObjectMeta: metav1.ObjectMeta{
			Name:        name,
			Namespace:   ns,
			Annotations: ann,
		},
	}
}

func newWakeTestClient(t *testing.T, objs ...client.Object) *wakeCountingClient {
	t.Helper()
	fc := fake.NewClientBuilder().WithScheme(newWakeTestScheme(t)).WithObjects(objs...).Build()
	return &wakeCountingClient{Client: fc}
}

func TestWakeHandler_AuthFailClosed(t *testing.T) {
	env := newWakeTestEnv("default", "demo", true, nil)
	c := newWakeTestClient(t, env)

	t.Run("unconfigured token rejects request even with empty header", func(t *testing.T) {
		h := NewWakeHandler(c, "   \n", slog.Default(), nil)

		for _, headerVal := range []string{"", "anything"} {
			req := httptest.NewRequest(http.MethodPost, "/internal/v1/wake/demo", nil)
			if headerVal != "" {
				req.Header.Set("X-Diverge-Proxy-Token", headerVal)
			}
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			assert.Equal(t, http.StatusUnauthorized, rec.Code)
		}

		// Also explicitly set empty header value.
		reqEmpty := httptest.NewRequest(http.MethodPost, "/internal/v1/wake/demo", nil)
		reqEmpty.Header["X-Diverge-Proxy-Token"] = []string{""}
		recEmpty := httptest.NewRecorder()
		h.ServeHTTP(recEmpty, reqEmpty)
		assert.Equal(t, http.StatusUnauthorized, recEmpty.Code)
		assert.Zero(t, c.updateCalls.Load())
	})

	t.Run("missing wrong and duplicate tokens rejected", func(t *testing.T) {
		h := NewWakeHandler(c, "secret-token", slog.Default(), nil)

		cases := []struct {
			name    string
			headers []string
		}{
			{name: "missing"},
			{name: "wrong", headers: []string{"wrong-token"}},
			{name: "duplicate", headers: []string{"secret-token", "extra"}},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				req := httptest.NewRequest(http.MethodPost, "/internal/v1/wake/demo", nil)
				for _, v := range tc.headers {
					req.Header.Add("X-Diverge-Proxy-Token", v)
				}
				rec := httptest.NewRecorder()
				h.ServeHTTP(rec, req)
				assert.Equal(t, http.StatusUnauthorized, rec.Code)
			})
		}
		assert.Zero(t, c.updateCalls.Load())
	})
}

func TestWakeHandler_MethodNotAllowed(t *testing.T) {
	c := newWakeTestClient(t, newWakeTestEnv("default", "demo", true, nil))
	h := NewWakeHandler(c, "secret-token", slog.Default(), nil)

	for _, method := range []string{http.MethodGet, http.MethodPut, http.MethodDelete, http.MethodPatch, http.MethodHead} {
		t.Run(method, func(t *testing.T) {
			req := httptest.NewRequest(method, "/internal/v1/wake/demo", nil)
			req.Header.Set("X-Diverge-Proxy-Token", "secret-token")
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			assert.Equal(t, http.StatusMethodNotAllowed, rec.Code)
			assert.Equal(t, http.MethodPost, rec.Header().Get("Allow"))
		})
	}
	assert.Zero(t, c.updateCalls.Load())
}

func TestWakeHandler_ValidationErrors(t *testing.T) {
	c := newWakeTestClient(t)
	h := NewWakeHandler(c, "secret-token", slog.Default(), nil)

	longName := strings.Repeat("a", 64)
	cases := []struct {
		name string
		path string
	}{
		{name: "empty env", path: "/internal/v1/wake/"},
		{name: "uppercase env", path: "/internal/v1/wake/Demo"},
		{name: "underscore env", path: "/internal/v1/wake/demo_env"},
		{name: "nested slash env", path: "/internal/v1/wake/ns/demo"},
		{name: "trailing slash env", path: "/internal/v1/wake/demo/"},
		{name: "too long env", path: "/internal/v1/wake/" + longName},
		{name: "traversal path", path: "/foo/../internal/v1/wake/demo"},
		{name: "empty namespace param", path: "/internal/v1/wake/demo?namespace="},
		{name: "invalid namespace param", path: "/internal/v1/wake/demo?namespace=Bad_NS"},
		{name: "too long namespace param", path: "/internal/v1/wake/demo?namespace=" + longName},
		{name: "duplicate namespace param", path: "/internal/v1/wake/demo?namespace=ns-a&namespace=ns-b"},
		{name: "malformed query string", path: "/internal/v1/wake/demo?namespace=%ZZ"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, tc.path, nil)
			req.Header.Set("X-Diverge-Proxy-Token", "secret-token")
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			assert.Equal(t, http.StatusBadRequest, rec.Code)
			assert.Contains(t, rec.Header().Get("Content-Type"), "application/json")
		})
	}
}

func TestWakeHandler_NotFoundAndAmbiguousConflict(t *testing.T) {
	envA := newWakeTestEnv("team-a", "shared-env", true, nil)
	envB := newWakeTestEnv("team-b", "shared-env", true, nil)
	c := newWakeTestClient(t, envA, envB)
	h := NewWakeHandler(c, "secret-token", slog.Default(), nil)

	t.Run("missing without namespace returns 404", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/internal/v1/wake/missing", nil)
		req.Header.Set("X-Diverge-Proxy-Token", "secret-token")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		assert.Equal(t, http.StatusNotFound, rec.Code)
	})

	t.Run("missing with namespace returns 404", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/internal/v1/wake/shared-env?namespace=team-c", nil)
		req.Header.Set("X-Diverge-Proxy-Token", "secret-token")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		assert.Equal(t, http.StatusNotFound, rec.Code)
	})

	t.Run("ambiguous across namespaces without query returns 409", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/internal/v1/wake/shared-env", nil)
		req.Header.Set("X-Diverge-Proxy-Token", "secret-token")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		assert.Equal(t, http.StatusConflict, rec.Code)
		assert.Zero(t, c.updateCalls.Load())
	})

	t.Run("disambiguated with namespace query returns 202", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/internal/v1/wake/shared-env?namespace=team-b", nil)
		req.Header.Set("X-Diverge-Proxy-Token", "secret-token")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		assert.Equal(t, http.StatusAccepted, rec.Code)

		var resp WakeResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		assert.Equal(t, "shared-env", resp.Environment)
		assert.Equal(t, "team-b", resp.Namespace)
		assert.Equal(t, "waking", resp.Status)
		assert.False(t, resp.Deduplicated)
		assert.Equal(t, int64(1), c.updateCalls.Load())
	})
}

func TestWakeHandler_AlreadyAwakeReturns200(t *testing.T) {
	env := newWakeTestEnv("default", "awake-env", false, nil)
	c := newWakeTestClient(t, env)
	h := NewWakeHandler(c, "secret-token", slog.Default(), nil)

	req := httptest.NewRequest(http.MethodPost, "/internal/v1/wake/awake-env", nil)
	req.Header.Set("X-Diverge-Proxy-Token", "secret-token")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusOK, rec.Code)
	var resp WakeResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	assert.Equal(t, "awake-env", resp.Environment)
	assert.Equal(t, "default", resp.Namespace)
	assert.Equal(t, "awake", resp.Status)
	assert.Zero(t, c.updateCalls.Load())
}

func TestWakeHandler_WakesHibernatedEnvAndRecordsMetrics(t *testing.T) {
	hibStart := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	now := hibStart.Add(20 * time.Minute)
	env := newWakeTestEnv("preview", "demo-pr-1", true, map[string]string{
		metrics.AnnotationHibernatedAt:      hibStart.Format(time.RFC3339),
		metrics.AnnotationHibernatedSeconds: "60",
	})
	c := newWakeTestClient(t, env)

	var logBuf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, nil))
	h := NewWakeHandler(c, "secret-token", logger, NewAuditLogger(logger))
	h.nowFn = func() time.Time { return now }

	req := httptest.NewRequest(http.MethodPost, "/internal/v1/wake/demo-pr-1?namespace=preview", nil)
	req.Header.Set("X-Diverge-Proxy-Token", "secret-token")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusAccepted, rec.Code)
	assert.Empty(t, req.Header.Get("X-Diverge-Proxy-Token"), "token header must be stripped")
	assert.Equal(t, int64(1), c.updateCalls.Load())

	var resp WakeResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	assert.Equal(t, "demo-pr-1", resp.Environment)
	assert.Equal(t, "preview", resp.Namespace)
	assert.Equal(t, "waking", resp.Status)
	assert.False(t, resp.Deduplicated)

	var updated v1alpha1.Environment
	require.NoError(t, c.Get(context.Background(), client.ObjectKey{Namespace: "preview", Name: "demo-pr-1"}, &updated))
	assert.Empty(t, updated.Annotations[metrics.AnnotationHibernated])
	assert.Empty(t, updated.Annotations[metrics.AnnotationHibernatedAt])
	assert.Equal(t, "1260", updated.Annotations[metrics.AnnotationHibernatedSeconds])
	assert.Equal(t, now.Format(time.RFC3339), updated.Annotations[metrics.AnnotationLastTrafficAt])
	assert.Contains(t, logBuf.String(), `"event":"resource.woken"`)
	assert.Contains(t, logBuf.String(), `"name":"demo-pr-1"`)
	assert.Contains(t, logBuf.String(), `"namespace":"preview"`)
}

func TestWakeHandler_NamespaceAllowlistAndPreviewGroupGuard(t *testing.T) {
	t.Run("disallowed explicit namespace returns 403", func(t *testing.T) {
		c := newWakeTestClient(t, newWakeTestEnv("blocked-ns", "demo", true, nil))
		h := NewWakeHandler(c, "secret-token", slog.Default(), nil).WithNamespaceFilter(func(ns string) bool {
			return ns == "allowed-ns"
		})
		req := httptest.NewRequest(http.MethodPost, "/internal/v1/wake/demo?namespace=blocked-ns", nil)
		req.Header.Set("X-Diverge-Proxy-Token", "secret-token")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		assert.Equal(t, http.StatusForbidden, rec.Code)
		assert.Zero(t, c.updateCalls.Load())
	})

	t.Run("disallowed namespaces excluded from unscoped lookup", func(t *testing.T) {
		envBlocked := newWakeTestEnv("blocked-ns", "shared-env", true, nil)
		envAllowed := newWakeTestEnv("allowed-ns", "shared-env", true, nil)
		envOnlyBlocked := newWakeTestEnv("blocked-ns", "only-blocked", true, nil)
		c := newWakeTestClient(t, envBlocked, envAllowed, envOnlyBlocked)
		h := NewWakeHandler(c, "secret-token", slog.Default(), nil).WithNamespaceFilter(func(ns string) bool {
			return ns == "allowed-ns"
		})

		// Resolves only allowed-ns instead of returning 409 Conflict.
		reqShared := httptest.NewRequest(http.MethodPost, "/internal/v1/wake/shared-env", nil)
		reqShared.Header.Set("X-Diverge-Proxy-Token", "secret-token")
		recShared := httptest.NewRecorder()
		h.ServeHTTP(recShared, reqShared)
		assert.Equal(t, http.StatusAccepted, recShared.Code)
		var resp WakeResponse
		require.NoError(t, json.Unmarshal(recShared.Body.Bytes(), &resp))
		assert.Equal(t, "allowed-ns", resp.Namespace)
		assert.Equal(t, int64(1), c.updateCalls.Load())

		// Environment existing only in disallowed namespace returns 404.
		reqBlocked := httptest.NewRequest(http.MethodPost, "/internal/v1/wake/only-blocked", nil)
		reqBlocked.Header.Set("X-Diverge-Proxy-Token", "secret-token")
		recBlocked := httptest.NewRecorder()
		h.ServeHTTP(recBlocked, reqBlocked)
		assert.Equal(t, http.StatusNotFound, recBlocked.Code)
		assert.Equal(t, int64(1), c.updateCalls.Load())
	})

	t.Run("PreviewGroup-attached hibernated env returns 409 without mutating annotations", func(t *testing.T) {
		env := newWakeTestEnv("default", "attached-env", true, map[string]string{
			previewgroup.AnnotationAttachedPreviewGroup: "pg-main",
		})
		c := newWakeTestClient(t, env)
		h := NewWakeHandler(c, "secret-token", slog.Default(), nil)

		req := httptest.NewRequest(http.MethodPost, "/internal/v1/wake/attached-env", nil)
		req.Header.Set("X-Diverge-Proxy-Token", "secret-token")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		assert.Equal(t, http.StatusConflict, rec.Code)
		assert.Contains(t, rec.Body.String(), "PreviewGroup")
		assert.Zero(t, c.updateCalls.Load())

		var stored v1alpha1.Environment
		require.NoError(t, c.Get(context.Background(), client.ObjectKey{Namespace: "default", Name: "attached-env"}, &stored))
		assert.Equal(t, "true", stored.Annotations[metrics.AnnotationHibernated])
		assert.Equal(t, "pg-main", stored.Annotations[previewgroup.AnnotationAttachedPreviewGroup])
	})
}

func TestWakeHandler_CooldownDeduplicationAndExpiry(t *testing.T) {
	baseTime := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	current := baseTime
	hibAt := baseTime.Add(-5 * time.Minute).Format(time.RFC3339)

	env := newWakeTestEnv("default", "demo", true, map[string]string{
		metrics.AnnotationHibernatedAt: hibAt,
	})
	env.UID = types.UID("uid-1")
	c := newWakeTestClient(t, env)
	h := NewWakeHandler(c, "secret-token", slog.Default(), nil)
	h.nowFn = func() time.Time { return current }

	// First wake triggers Update.
	req1 := httptest.NewRequest(http.MethodPost, "/internal/v1/wake/demo", nil)
	req1.Header.Set("X-Diverge-Proxy-Token", "secret-token")
	rec1 := httptest.NewRecorder()
	h.ServeHTTP(rec1, req1)
	require.Equal(t, http.StatusAccepted, rec1.Code)
	assert.Equal(t, int64(1), c.updateCalls.Load())

	// Simulate controller not having cleared hibernation yet during burst requests (same episode).
	var stored v1alpha1.Environment
	require.NoError(t, c.Get(context.Background(), client.ObjectKey{Namespace: "default", Name: "demo"}, &stored))
	stored.Annotations[metrics.AnnotationHibernated] = "true"
	stored.Annotations[metrics.AnnotationHibernatedAt] = hibAt
	require.NoError(t, c.Client.Update(context.Background(), &stored))

	// Within 15s cooldown -> 202 deduplicated, NO second Update.
	current = baseTime.Add(14 * time.Second)
	for range 5 {
		req := httptest.NewRequest(http.MethodPost, "/internal/v1/wake/demo", nil)
		req.Header.Set("X-Diverge-Proxy-Token", "secret-token")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		assert.Equal(t, http.StatusAccepted, rec.Code)

		var resp WakeResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		assert.True(t, resp.Deduplicated)
		assert.Equal(t, "waking", resp.Status)
	}
	assert.Equal(t, int64(1), c.updateCalls.Load())

	// Re-hibernated with a new hibernated-at timestamp within the cooldown window wakes immediately.
	require.NoError(t, c.Get(context.Background(), client.ObjectKey{Namespace: "default", Name: "demo"}, &stored))
	newHibAt := baseTime.Add(10 * time.Second).Format(time.RFC3339)
	stored.Annotations[metrics.AnnotationHibernatedAt] = newHibAt
	require.NoError(t, c.Client.Update(context.Background(), &stored))

	reqNewEpisode := httptest.NewRequest(http.MethodPost, "/internal/v1/wake/demo", nil)
	reqNewEpisode.Header.Set("X-Diverge-Proxy-Token", "secret-token")
	recNewEpisode := httptest.NewRecorder()
	h.ServeHTTP(recNewEpisode, reqNewEpisode)
	assert.Equal(t, http.StatusAccepted, recNewEpisode.Code)
	var respNewEpisode WakeResponse
	require.NoError(t, json.Unmarshal(recNewEpisode.Body.Bytes(), &respNewEpisode))
	assert.False(t, respNewEpisode.Deduplicated)
	assert.Equal(t, int64(2), c.updateCalls.Load())

	// Recreated env with a new UID within the cooldown window wakes immediately even with same hibernated-at.
	require.NoError(t, c.Get(context.Background(), client.ObjectKey{Namespace: "default", Name: "demo"}, &stored))
	stored.Annotations[metrics.AnnotationHibernated] = "true"
	stored.Annotations[metrics.AnnotationHibernatedAt] = newHibAt
	stored.UID = types.UID("uid-2")
	require.NoError(t, c.Client.Update(context.Background(), &stored))

	reqNewUID := httptest.NewRequest(http.MethodPost, "/internal/v1/wake/demo", nil)
	reqNewUID.Header.Set("X-Diverge-Proxy-Token", "secret-token")
	recNewUID := httptest.NewRecorder()
	h.ServeHTTP(recNewUID, reqNewUID)
	assert.Equal(t, http.StatusAccepted, recNewUID.Code)
	var respNewUID WakeResponse
	require.NoError(t, json.Unmarshal(recNewUID.Body.Bytes(), &respNewUID))
	assert.False(t, respNewUID.Deduplicated)
	assert.Equal(t, int64(3), c.updateCalls.Load())

	// Simulate same episode still hibernated after 15s cooldown expires -> Update fires.
	require.NoError(t, c.Get(context.Background(), client.ObjectKey{Namespace: "default", Name: "demo"}, &stored))
	stored.Annotations[metrics.AnnotationHibernated] = "true"
	stored.Annotations[metrics.AnnotationHibernatedAt] = newHibAt
	require.NoError(t, c.Client.Update(context.Background(), &stored))

	current = baseTime.Add(30 * time.Second)
	reqAfter := httptest.NewRequest(http.MethodPost, "/internal/v1/wake/demo", nil)
	reqAfter.Header.Set("X-Diverge-Proxy-Token", "secret-token")
	recAfter := httptest.NewRecorder()
	h.ServeHTTP(recAfter, reqAfter)
	assert.Equal(t, http.StatusAccepted, recAfter.Code)
	var respAfter WakeResponse
	require.NoError(t, json.Unmarshal(recAfter.Body.Bytes(), &respAfter))
	assert.False(t, respAfter.Deduplicated)
	assert.Equal(t, int64(4), c.updateCalls.Load())
}

func TestWakeHandler_FailedUpdateReleasesCooldown(t *testing.T) {
	env := newWakeTestEnv("default", "demo", true, nil)
	c := newWakeTestClient(t, env)
	var failFirst atomic.Bool
	failFirst.Store(true)
	c.updateErrFn = func() error {
		if failFirst.CompareAndSwap(true, false) {
			return errors.New("transient apiserver failure")
		}
		return nil
	}

	h := NewWakeHandler(c, "secret-token", slog.Default(), nil)
	req1 := httptest.NewRequest(http.MethodPost, "/internal/v1/wake/demo", nil)
	req1.Header.Set("X-Diverge-Proxy-Token", "secret-token")
	rec1 := httptest.NewRecorder()
	h.ServeHTTP(rec1, req1)
	assert.Equal(t, http.StatusInternalServerError, rec1.Code)

	// Immediate retry succeeds because reservation was released on Update error.
	req2 := httptest.NewRequest(http.MethodPost, "/internal/v1/wake/demo", nil)
	req2.Header.Set("X-Diverge-Proxy-Token", "secret-token")
	rec2 := httptest.NewRecorder()
	h.ServeHTTP(rec2, req2)
	assert.Equal(t, http.StatusAccepted, rec2.Code)
	assert.Equal(t, int64(2), c.updateCalls.Load())
}

func TestWakeHandler_BoundedStateCleanupAndConcurrentStress(t *testing.T) {
	t.Run("fails closed with 429 when full without evicting active reservations", func(t *testing.T) {
		now := time.Date(2026, 12, 25, 14, 0, 0, 0, time.UTC)
		overflowEnv := newWakeTestEnv("ns", "overflow-env", true, nil)
		c := newWakeTestClient(t, overflowEnv)
		h := NewWakeHandler(c, "secret-token", slog.Default(), nil)
		h.maxEntries = 3
		h.cooldown = 15 * time.Second
		h.nowFn = func() time.Time { return now }

		// Fill all 3 active cooldown slots.
		activeKeys := []wakeKey{
			{namespace: "ns", name: "env-0"},
			{namespace: "ns", name: "env-1"},
			{namespace: "ns", name: "env-2"},
		}
		for _, k := range activeKeys {
			assert.Equal(t, wakeReserved, h.reserveWake(k, now))
		}

		// 4th distinct key must return 429 Too Many Requests with Retry-After: 15.
		req := httptest.NewRequest(http.MethodPost, "/internal/v1/wake/overflow-env?namespace=ns", nil)
		req.Header.Set("X-Diverge-Proxy-Token", "secret-token")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		assert.Equal(t, http.StatusTooManyRequests, rec.Code)
		assert.Equal(t, "15", rec.Header().Get("Retry-After"))
		assert.Zero(t, c.updateCalls.Load())

		// Active reservations must remain intact (not evicted).
		for _, k := range activeKeys {
			assert.Equal(t, wakeDeduplicated, h.reserveWake(k, now.Add(time.Second)))
		}
		h.mu.Lock()
		assert.Equal(t, 3, len(h.lastWake))
		h.mu.Unlock()

		// Advance past cooldown: expired entries are pruned and a new key succeeds.
		later := now.Add(30 * time.Second)
		assert.Equal(t, wakeReserved, h.reserveWake(wakeKey{namespace: "ns", name: "fresh"}, later))
		h.mu.Lock()
		assert.Equal(t, 1, len(h.lastWake))
		h.mu.Unlock()
	})

	t.Run("concurrent wakes deduplicate to single update under race detector", func(t *testing.T) {
		env := newWakeTestEnv("default", "race-env", true, nil)
		c := newWakeTestClient(t, env)
		h := NewWakeHandler(c, "secret-token", slog.Default(), nil)
		h.maxEntries = 8

		const workers = 50
		var wg sync.WaitGroup
		start := make(chan struct{})
		codes := make(chan int, workers)

		for range workers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				req := httptest.NewRequest(http.MethodPost, "/internal/v1/wake/race-env", nil)
				req.Header.Set("X-Diverge-Proxy-Token", "secret-token")
				rec := httptest.NewRecorder()
				h.ServeHTTP(rec, req)
				codes <- rec.Code
			}()
		}

		close(start)
		wg.Wait()
		close(codes)

		var acceptedCount int
		for code := range codes {
			assert.True(t, code == http.StatusAccepted || code == http.StatusOK, "unexpected status code %d", code)
			if code == http.StatusAccepted {
				acceptedCount++
			}
		}
		assert.GreaterOrEqual(t, acceptedCount, 1)
		assert.Equal(t, int64(1), c.updateCalls.Load())
	})
}

func TestTunnelProxy_WakeEndpointIntegration(t *testing.T) {
	env := newWakeTestEnv("default", "demo", true, nil)
	c := newWakeTestClient(t, env)

	t.Run("fails closed when ProxyAuthToken is empty", func(t *testing.T) {
		tm := NewTunnelManagerWithConfig(TunnelManagerConfig{
			CRDClient: c,
		})
		srv := NewTunnelProxyServer(tm, 18081, slog.Default())
		req := httptest.NewRequest(http.MethodPost, "/internal/v1/wake/demo", nil)
		rec := httptest.NewRecorder()
		srv.Handler.ServeHTTP(rec, req)
		assert.Equal(t, http.StatusUnauthorized, rec.Code)
		assert.Zero(t, c.updateCalls.Load())
	})

	for _, tc := range []struct {
		name                  string
		resolverOnly          bool
		dedicatedResolverPort bool
	}{
		{name: "resolver-only token rejected on wake", resolverOnly: true, dedicatedResolverPort: false},
		{name: "dedicated resolver port with resolver-only rejects wake", resolverOnly: true, dedicatedResolverPort: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			localClient := newWakeTestClient(t, newWakeTestEnv("default", "demo", true, nil))
			tm := NewTunnelManagerWithConfig(TunnelManagerConfig{
				CRDClient:             localClient,
				ProxyAuthToken:        "secret-proxy-token",
				ProxyAuthResolverOnly: tc.resolverOnly,
				DedicatedResolverPort: tc.dedicatedResolverPort,
				ProxyServiceAddr:      "diverge-tunnel-proxy.diverge-system.svc.cluster.local:8081",
			})
			srv := NewTunnelProxyServer(tm, 18081, slog.Default())

			req := httptest.NewRequest(http.MethodPost, "/internal/v1/wake/demo", nil)
			req.Host = "diverge-tunnel-proxy.diverge-system.svc.cluster.local:8081"
			req.Header.Set("X-Diverge-Proxy-Token", "secret-proxy-token")
			rec := httptest.NewRecorder()
			srv.Handler.ServeHTTP(rec, req)
			assert.Equal(t, http.StatusUnauthorized, rec.Code)
			assert.Zero(t, localClient.updateCalls.Load())
		})
	}

	t.Run("dedicated WakeAuthToken succeeds in resolverOnly mode while ProxyAuthToken is rejected", func(t *testing.T) {
		for _, dedicatedResolverPort := range []bool{false, true} {
			name := "shared-port"
			if dedicatedResolverPort {
				name = "dedicated-resolver-port"
			}
			t.Run(name, func(t *testing.T) {
				localClient := newWakeTestClient(t, newWakeTestEnv("default", "demo", true, nil))
				tm := NewTunnelManagerWithConfig(TunnelManagerConfig{
					CRDClient:             localClient,
					ProxyAuthToken:        "resolver-only-token",
					WakeAuthToken:         "dedicated-wake-token",
					ProxyAuthResolverOnly: true,
					DedicatedResolverPort: dedicatedResolverPort,
					ProxyServiceAddr:      "diverge-tunnel-proxy.diverge-system.svc.cluster.local:8081",
				})
				srv := NewTunnelProxyServer(tm, 18081, slog.Default())

				// Resolver-only ProxyAuthToken must still be rejected with 401.
				reqResolverTok := httptest.NewRequest(http.MethodPost, "/internal/v1/wake/demo", nil)
				reqResolverTok.Host = "diverge-tunnel-proxy.diverge-system.svc.cluster.local:8081"
				reqResolverTok.Header.Set("X-Diverge-Proxy-Token", "resolver-only-token")
				recResolverTok := httptest.NewRecorder()
				srv.Handler.ServeHTTP(recResolverTok, reqResolverTok)
				assert.Equal(t, http.StatusUnauthorized, recResolverTok.Code)
				assert.Zero(t, localClient.updateCalls.Load())

				// Dedicated WakeAuthToken must succeed with 202.
				reqWakeTok := httptest.NewRequest(http.MethodPost, "/internal/v1/wake/demo", nil)
				reqWakeTok.Host = "diverge-tunnel-proxy.diverge-system.svc.cluster.local:8081"
				reqWakeTok.Header.Set("X-Diverge-Proxy-Token", "dedicated-wake-token")
				recWakeTok := httptest.NewRecorder()
				srv.Handler.ServeHTTP(recWakeTok, reqWakeTok)
				assert.Equal(t, http.StatusAccepted, recWakeTok.Code)
				assert.Empty(t, reqWakeTok.Header.Get("X-Diverge-Proxy-Token"))
				assert.Equal(t, int64(1), localClient.updateCalls.Load())
			})
		}
	})

	t.Run("global proxy token", func(t *testing.T) {
		localClient := newWakeTestClient(t,
			newWakeTestEnv("allowed-ns", "demo", true, nil),
			newWakeTestEnv("blocked-ns", "demo", true, nil),
		)
		tm := NewTunnelManagerWithConfig(TunnelManagerConfig{
			CRDClient:         localClient,
			ProxyAuthToken:    "secret-proxy-token",
			AllowedNamespaces: []string{"allowed-ns"},
			ProxyServiceAddr:  "diverge-tunnel-proxy.diverge-system.svc.cluster.local:8081",
		})
		srv := NewTunnelProxyServer(tm, 18081, slog.Default())

		// Missing token -> 401
		reqNoTok := httptest.NewRequest(http.MethodPost, "/internal/v1/wake/demo", nil)
		recNoTok := httptest.NewRecorder()
		srv.Handler.ServeHTTP(recNoTok, reqNoTok)
		assert.Equal(t, http.StatusUnauthorized, recNoTok.Code)

		// Routing intent blocks wake handler and routes to proxy (502).
		reqIntent := httptest.NewRequest(http.MethodPost, "/internal/v1/wake/demo", nil)
		reqIntent.Header.Set("X-Diverge-Env", "demo")
		reqIntent.Header.Set("X-Diverge-Namespace", "allowed-ns")
		reqIntent.Header.Set("X-Diverge-Proxy-Token", "secret-proxy-token")
		recIntent := httptest.NewRecorder()
		srv.Handler.ServeHTTP(recIntent, reqIntent)
		assert.Equal(t, http.StatusBadGateway, recIntent.Code)
		assert.Zero(t, localClient.updateCalls.Load())

		// Per-tunnel Host blocks wake handler and routes to proxy (502).
		reqHost := httptest.NewRequest(http.MethodPost, "/internal/v1/wake/demo", nil)
		reqHost.Host = "diverge-tunnel-demo.allowed-ns.svc.cluster.local:8081"
		reqHost.Header.Set("X-Diverge-Proxy-Token", "secret-proxy-token")
		recHost := httptest.NewRecorder()
		srv.Handler.ServeHTTP(recHost, reqHost)
		assert.Equal(t, http.StatusBadGateway, recHost.Code)
		assert.Zero(t, localClient.updateCalls.Load())

		// Disallowed explicit namespace -> 403.
		reqBlocked := httptest.NewRequest(http.MethodPost, "/internal/v1/wake/demo?namespace=blocked-ns", nil)
		reqBlocked.Host = "diverge-tunnel-proxy.diverge-system.svc.cluster.local:8081"
		reqBlocked.Header.Set("X-Diverge-Proxy-Token", "secret-proxy-token")
		recBlocked := httptest.NewRecorder()
		srv.Handler.ServeHTTP(recBlocked, reqBlocked)
		assert.Equal(t, http.StatusForbidden, recBlocked.Code)
		assert.Zero(t, localClient.updateCalls.Load())

		// Valid unscoped wake request excludes blocked-ns, wakes allowed-ns (202), and strips token.
		reqOK := httptest.NewRequest(http.MethodPost, "/internal/v1/wake/demo", nil)
		reqOK.Host = "diverge-tunnel-proxy.diverge-system.svc.cluster.local:8081"
		reqOK.Header.Set("X-Diverge-Proxy-Token", "secret-proxy-token")
		recOK := httptest.NewRecorder()
		srv.Handler.ServeHTTP(recOK, reqOK)
		assert.Equal(t, http.StatusAccepted, recOK.Code)
		assert.Empty(t, reqOK.Header.Get("X-Diverge-Proxy-Token"))
		var resp WakeResponse
		require.NoError(t, json.Unmarshal(recOK.Body.Bytes(), &resp))
		assert.Equal(t, "allowed-ns", resp.Namespace)
		assert.Equal(t, int64(1), localClient.updateCalls.Load())
	})
}
