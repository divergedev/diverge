package proxy

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/divergedev/diverge/api/v1alpha1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNewHTTPWakeTrigger_FailClosedValidation(t *testing.T) {
	tests := []struct {
		name    string
		baseURL string
		token   string
		wantErr string
	}{
		{name: "empty url", baseURL: "", token: "tok", wantErr: "wake URL is required"},
		{name: "empty token", baseURL: "http://server:8081", token: "  ", wantErr: "wake auth token is required"},
		{name: "unsupported scheme", baseURL: "ftp://server:8081", token: "tok", wantErr: "unsupported wake URL scheme"},
		{name: "missing host", baseURL: "http://", token: "tok", wantErr: "must include a host"},
		{name: "userinfo forbidden", baseURL: "http://user:pass@server:8081", token: "tok", wantErr: "must not contain userinfo"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tr, err := NewHTTPWakeTrigger(tt.baseURL, tt.token, nil)
			require.Error(t, err)
			assert.Nil(t, tr)
			assert.Contains(t, err.Error(), tt.wantErr)
		})
	}
}

func TestHTTPWakeTrigger_SuccessRedirectAndSanitization(t *testing.T) {
	const secret = "super-secret-wake-token"

	t.Run("success with namespace and auth header", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, http.MethodPost, r.Method)
			assert.Equal(t, "/internal/v1/wake/mr-42", r.URL.Path)
			assert.Equal(t, "previews", r.URL.Query().Get("namespace"))
			assert.Equal(t, secret, r.Header.Get("X-Diverge-Proxy-Token"))
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusAccepted)
			_ = json.NewEncoder(w).Encode(map[string]any{"status": "waking", "deduplicated": true})
		}))
		defer srv.Close()

		tr, err := NewHTTPWakeTrigger(srv.URL, secret, nil)
		require.NoError(t, err)

		res, err := tr.Wake(context.Background(), "previews", "mr-42")
		require.NoError(t, err)
		assert.Equal(t, "waking", res.Status)
		assert.True(t, res.Deduplicated)
	})

	t.Run("blocks redirects", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "http://169.254.169.254/latest/meta-data", http.StatusFound)
		}))
		defer srv.Close()

		tr, err := NewHTTPWakeTrigger(srv.URL, secret, nil)
		require.NoError(t, err)

		_, err = tr.Wake(context.Background(), "previews", "mr-42")
		require.Error(t, err)
		assert.NotContains(t, err.Error(), secret)
	})

	t.Run("caps oversized body and handles non-2xx safely", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(strings.Repeat(secret, 500)))
		}))
		defer srv.Close()

		tr, err := NewHTTPWakeTrigger(srv.URL, secret, nil)
		require.NoError(t, err)

		_, err = tr.Wake(context.Background(), "previews", "mr-42")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "HTTP 403")
		assert.NotContains(t, err.Error(), secret)
	})

	t.Run("rejects invalid env or namespace", func(t *testing.T) {
		tr, err := NewHTTPWakeTrigger("http://127.0.0.1:8081", secret, nil)
		require.NoError(t, err)

		_, err = tr.Wake(context.Background(), "previews", "../escape")
		require.Error(t, err)
		_, err = tr.Wake(context.Background(), "BAD_NS", "mr-42")
		require.Error(t, err)
	})

	t.Run("fails closed on truncated 202 body read error without leaking token", func(t *testing.T) {
		client := &http.Client{
			Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusAccepted,
					Header:     make(http.Header),
					Body:       errReadCloser{err: errors.New("unexpected EOF " + secret)},
				}, nil
			}),
		}
		tr, err := NewHTTPWakeTrigger("http://127.0.0.1:8081", secret, client)
		require.NoError(t, err)

		_, err = tr.Wake(context.Background(), "previews", "mr-42")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to read wake response")
		assert.NotContains(t, err.Error(), secret)
	})
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type errReadCloser struct{ err error }

func (e errReadCloser) Read([]byte) (int, error) { return 0, e.err }
func (e errReadCloser) Close() error             { return nil }

type spyWakeTrigger struct {
	calls atomic.Int32
	block chan struct{}
	res   WakeResult
	err   error
}

func (s *spyWakeTrigger) Wake(ctx context.Context, namespace, name string) (WakeResult, error) {
	s.calls.Add(1)
	if s.block != nil {
		select {
		case <-s.block:
		case <-ctx.Done():
			return WakeResult{}, ctx.Err()
		}
	}
	if s.err != nil {
		return WakeResult{}, s.err
	}
	return s.res, nil
}

func setupWakeProxy(t *testing.T, lister *mockEnvironmentLister, trigger WakeTrigger) *Server {
	t.Helper()
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("awake"))
	}))
	t.Cleanup(backend.Close)

	srv, err := NewServer(Config{
		BaseURL:       backend.URL,
		HeaderKey:     "x-diverge-env",
		PreviewDomain: "preview.example.com",
		Port:          8080,
		WakeTrigger:   trigger,
	}, lister)
	require.NoError(t, err)
	return srv
}

func TestProxy_WakeOnHTTP(t *testing.T) {
	t.Run("GET HTML wakes hibernated env and dedupes concurrent requests", func(t *testing.T) {
		lister := &mockEnvironmentLister{
			envs: map[string]*EnvironmentInfo{
				"mr-99": {Name: "mr-99", Namespace: "previews", Phase: string(v1alpha1.PhaseRunning), Hibernated: true},
			},
		}
		block := make(chan struct{})
		spy := &spyWakeTrigger{block: block, res: WakeResult{Status: "waking"}}
		srv := setupWakeProxy(t, lister, spy)

		var wg sync.WaitGroup
		codes := make([]int, 3)
		bodies := make([]string, 3)
		for i := 0; i < 3; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				req := httptest.NewRequest(http.MethodGet, "http://mr-99.preview.example.com/", nil)
				req.Header.Set("Accept", "text/html")
				w := httptest.NewRecorder()
				srv.ServeHTTP(w, req)
				codes[idx] = w.Code
				bodies[idx] = w.Body.String()
			}(i)
		}
		time.Sleep(50 * time.Millisecond)
		close(block)
		wg.Wait()

		assert.Equal(t, int32(1), spy.calls.Load(), "concurrent GET requests must coalesce to one wake call")
		for i := 0; i < 3; i++ {
			assert.Equal(t, http.StatusServiceUnavailable, codes[i])
			assert.Contains(t, bodies[i], "/-/api/wake-status")
		}
	})

	t.Run("GET JSON returns 503 JSON waking payload", func(t *testing.T) {
		lister := &mockEnvironmentLister{
			envs: map[string]*EnvironmentInfo{
				"mr-10": {Name: "mr-10", Namespace: "previews", Phase: string(v1alpha1.PhaseRunning), Hibernated: true},
			},
		}
		spy := &spyWakeTrigger{res: WakeResult{Status: "waking"}}
		srv := setupWakeProxy(t, lister, spy)

		req := httptest.NewRequest(http.MethodGet, "http://mr-10.preview.example.com/api", nil)
		req.Header.Set("Accept", "application/json")
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, req)

		assert.Equal(t, http.StatusServiceUnavailable, w.Code)
		assert.Equal(t, "5", w.Header().Get("Retry-After"))
		assert.Equal(t, "no-store", w.Header().Get("Cache-Control"))
		var payload map[string]any
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &payload))
		assert.Equal(t, "waking", payload["status"])
		assert.Equal(t, int32(1), spy.calls.Load())
	})

	t.Run("POST does not wake hibernated env", func(t *testing.T) {
		lister := &mockEnvironmentLister{
			envs: map[string]*EnvironmentInfo{
				"mr-11": {Name: "mr-11", Namespace: "previews", Phase: string(v1alpha1.PhaseRunning), Hibernated: true},
			},
		}
		spy := &spyWakeTrigger{res: WakeResult{Status: "waking"}}
		srv := setupWakeProxy(t, lister, spy)

		req := httptest.NewRequest(http.MethodPost, "http://mr-11.preview.example.com/mutate", nil)
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, req)

		assert.Equal(t, http.StatusServiceUnavailable, w.Code)
		assert.Equal(t, "5", w.Header().Get("Retry-After"))
		assert.Equal(t, int32(0), spy.calls.Load())
	})

	t.Run("PreviewGroup-attached hibernated env returns 409 and never wakes standalone", func(t *testing.T) {
		lister := &mockEnvironmentLister{
			envs: map[string]*EnvironmentInfo{
				"mr-12": {Name: "mr-12", Namespace: "previews", Phase: string(v1alpha1.PhaseRunning), Hibernated: true, AttachedPreviewGroup: true},
			},
		}
		spy := &spyWakeTrigger{res: WakeResult{Status: "waking"}}
		srv := setupWakeProxy(t, lister, spy)

		req := httptest.NewRequest(http.MethodGet, "http://mr-12.preview.example.com/", nil)
		req.Header.Set("Accept", "application/json")
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, req)

		assert.Equal(t, http.StatusConflict, w.Code)
		assert.Equal(t, int32(0), spy.calls.Load())
	})

	t.Run("nil WakeTrigger returns 503 hibernated", func(t *testing.T) {
		lister := &mockEnvironmentLister{
			envs: map[string]*EnvironmentInfo{
				"mr-13": {Name: "mr-13", Namespace: "previews", Phase: string(v1alpha1.PhaseRunning), Hibernated: true},
			},
		}
		srv := setupWakeProxy(t, lister, nil)

		req := httptest.NewRequest(http.MethodGet, "http://mr-13.preview.example.com/", nil)
		req.Header.Set("Accept", "application/json")
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, req)

		assert.Equal(t, http.StatusServiceUnavailable, w.Code)
		assert.Contains(t, w.Body.String(), "hibernated")

		htmlReq := httptest.NewRequest(http.MethodGet, "http://mr-13.preview.example.com/", nil)
		htmlReq.Header.Set("Accept", "text/html")
		htmlW := httptest.NewRecorder()
		srv.ServeHTTP(htmlW, htmlReq)
		assert.Equal(t, http.StatusServiceUnavailable, htmlW.Code)
		assert.Contains(t, htmlW.Body.String(), "Preview Environment Unavailable")
		assert.NotContains(t, htmlW.Body.String(), "Deployment Failed")
	})

	t.Run("wake failure returns sanitized 503", func(t *testing.T) {
		lister := &mockEnvironmentLister{
			envs: map[string]*EnvironmentInfo{
				"mr-14": {Name: "mr-14", Namespace: "previews", Phase: string(v1alpha1.PhaseRunning), Hibernated: true},
			},
		}
		spy := &spyWakeTrigger{err: errors.New("backend secret leaked")}
		srv := setupWakeProxy(t, lister, spy)

		req := httptest.NewRequest(http.MethodGet, "http://mr-14.preview.example.com/", nil)
		req.Header.Set("Accept", "application/json")
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, req)

		assert.Equal(t, http.StatusServiceUnavailable, w.Code)
		assert.NotContains(t, w.Body.String(), "backend secret leaked")
	})
}

func TestProxy_WakeStatusEndpoint(t *testing.T) {
	lister := &mockEnvironmentLister{
		envs: map[string]*EnvironmentInfo{
			"awake-env":      {Name: "awake-env", Namespace: "previews", Phase: string(v1alpha1.PhaseRunning), Hibernated: false},
			"hibernated-env": {Name: "hibernated-env", Namespace: "previews", Phase: string(v1alpha1.PhaseRunning), Hibernated: true},
			"deploying-env":  {Name: "deploying-env", Namespace: "previews", Phase: string(v1alpha1.PhaseDeploying), Hibernated: false},
		},
	}
	srv := setupWakeProxy(t, lister, &spyWakeTrigger{res: WakeResult{Status: "waking"}})

	cases := []struct {
		env        string
		wantStatus string
	}{
		{"awake-env", "awake"},
		{"hibernated-env", "hibernated"},
		{"deploying-env", "waking"},
		{"missing-env", "unavailable"},
	}

	for _, tc := range cases {
		req := httptest.NewRequest(http.MethodGet, "http://preview.example.com/-/api/wake-status?env="+tc.env, nil)
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, req)
		assert.Equal(t, http.StatusOK, w.Code)
		assert.Equal(t, "no-store", w.Header().Get("Cache-Control"))
		var got map[string]string
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &got))
		assert.Equal(t, tc.wantStatus, got["status"], "env=%s", tc.env)
	}

	// Trigger wake on hibernated-env and confirm wake-status reports "waking"
	wakeReq := httptest.NewRequest(http.MethodGet, "http://hibernated-env.preview.example.com/", nil)
	wakeW := httptest.NewRecorder()
	srv.ServeHTTP(wakeW, wakeReq)
	assert.Equal(t, http.StatusServiceUnavailable, wakeW.Code)

	statusReq := httptest.NewRequest(http.MethodGet, "http://preview.example.com/-/api/wake-status?env=hibernated-env", nil)
	statusW := httptest.NewRecorder()
	srv.ServeHTTP(statusW, statusReq)
	var got map[string]string
	require.NoError(t, json.Unmarshal(statusW.Body.Bytes(), &got))
	assert.Equal(t, "waking", got["status"])
}
