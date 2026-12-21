package agentrunner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestClassifyVerifyCommand(t *testing.T) {
	tests := []struct {
		cmd  string
		want string
	}{
		{"go test -short ./...", "go_test"},
		{"CGO_ENABLED=0 go test ./...", "go_test"},
		{"golangci-lint run ./...", "golangci_lint"},
		{"npx tsc --noEmit", "typecheck"},
		{"npm run typecheck", "typecheck"},
		{"pnpm run typecheck", "typecheck"},
		{"npm test -- --run", "npm_test"},
		{"pnpm test", "npm_test"},
		{"npx vitest run", "npm_test"},
		{"pytest -q", "pytest"},
		{"uv run pytest -q", "pytest"},
		{"make check", "make_check"},
		{"cat tsconfig.json", "verify_cmd"},
		{"echo go test", "verify_cmd"},
		{"./scripts/custom-verify.sh --secret-arg=foo", "verify_cmd"},
	}
	for _, tc := range tests {
		assert.Equal(t, tc.want, classifyVerifyCommand(tc.cmd), "cmd=%q", tc.cmd)
	}
}

func TestEmitProgress_StrictSchemaAuthAndNoOp(t *testing.T) {
	var (
		mu       sync.Mutex
		gotAuth  string
		gotBody  []byte
		hitCount int
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		hitCount++
		gotAuth = r.Header.Get("Authorization")
		gotBody, _ = io.ReadAll(r.Body)
		w.WriteHeader(http.StatusAccepted)
	}))
	defer srv.Close()

	// No-op when URL or token missing.
	rNoURL := NewRunner(&Config{EgressToken: "cvg1.run.9999999999.abc"})
	rNoURL.emitProgress(context.Background(), progressEvent{EventType: "turn_started", Turn: 1})

	rNoTok := NewRunner(&Config{ProgressSinkURL: srv.URL})
	rNoTok.emitProgress(context.Background(), progressEvent{EventType: "turn_started", Turn: 1})

	mu.Lock()
	assert.Equal(t, 0, hitCount)
	mu.Unlock()

	// Valid emission sends Bearer token and exact metadata keys only.
	var logs bytes.Buffer
	r := NewRunner(&Config{
		ProgressSinkURL: srv.URL,
		EgressToken:     "cvg1.run.9999999999.abc",
	})
	r.Logger = &logs

	ratio := 0.5
	exitCode := 0
	r.emitProgress(context.Background(), progressEvent{
		EventType:         "test_completed",
		Turn:              2,
		FilesTouchedCount: 3,
		CommandClass:      "go_test",
		ExitCode:          &exitCode,
		InputTokens:       100,
		OutputTokens:      25,
		CacheReadRatio:    &ratio,
	})

	mu.Lock()
	require.Equal(t, 1, hitCount)
	assert.Equal(t, "Bearer cvg1.run.9999999999.abc", gotAuth)
	mu.Unlock()

	var raw map[string]any
	require.NoError(t, json.Unmarshal(gotBody, &raw))
	assert.Equal(t, map[string]any{
		"event_type":          "test_completed",
		"turn":                float64(2),
		"files_touched_count": float64(3),
		"command_class":       "go_test",
		"exit_code":           float64(0),
		"input_tokens":        float64(100),
		"output_tokens":       float64(25),
		"cache_read_ratio":    float64(0.5),
	}, raw)
}

func TestEmitProgress_FailOpenAndNoTokenLeak(t *testing.T) {
	for _, status := range []int{http.StatusTooManyRequests, http.StatusInternalServerError} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(status)
		}))
		var logs bytes.Buffer
		tok := "cvg1.secret-run.9999999999.deadbeef"
		r := NewRunner(&Config{ProgressSinkURL: srv.URL, EgressToken: tok})
		r.Logger = &logs
		r.emitProgress(context.Background(), progressEvent{EventType: "turn_started", Turn: 1})
		srv.Close()
		assert.NotContains(t, logs.String(), tok)
		assert.Contains(t, logs.String(), "HTTP")
	}

	var logs bytes.Buffer
	tok := "cvg1.secret-run.9999999999.deadbeef"
	r := NewRunner(&Config{ProgressSinkURL: "ftp://bad.example/sink", EgressToken: tok})
	r.Logger = &logs
	r.emitProgress(context.Background(), progressEvent{EventType: "turn_started", Turn: 1})
	assert.NotContains(t, logs.String(), tok)
	assert.Contains(t, logs.String(), "progress sink disabled")

	// Unreachable endpoint fails open.
	logs.Reset()
	rUnreach := NewRunner(&Config{ProgressSinkURL: "http://127.0.0.1:1/sink", EgressToken: tok})
	rUnreach.Logger = &logs
	rUnreach.emitProgress(context.Background(), progressEvent{EventType: "turn_started", Turn: 1})
	assert.NotContains(t, logs.String(), tok)
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestEmitProgress_URLGuardAndErrorRedaction(t *testing.T) {
	tok := "cvg1.secret-run.9999999999.deadbeef"
	hit := false
	rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		hit = true
		return nil, errors.New("malformed HTTP response echoing " + tok)
	})

	// Reject cleartext HTTP to untrusted non-loopback host.
	var logs bytes.Buffer
	rExt := NewRunner(&Config{
		ProgressSinkURL: "http://external.example/internal/v1/sandbox-progress/r1",
		EgressToken:     tok,
	})
	rExt.HTTPClient = &http.Client{Transport: rt}
	rExt.Logger = &logs
	rExt.emitProgress(context.Background(), progressEvent{EventType: "turn_started", Turn: 1})
	assert.False(t, hit)
	assert.Contains(t, logs.String(), "progress sink disabled")

	// Reject cleartext HTTP to a host that does not match EgressURL.
	logs.Reset()
	rMismatch := NewRunner(&Config{
		ProgressSinkURL: "http://other.internal:8080/internal/v1/sandbox-progress/r1",
		EgressURL:       "http://egress.internal:8080",
		EgressToken:     tok,
	})
	rMismatch.HTTPClient = &http.Client{Transport: rt}
	rMismatch.Logger = &logs
	rMismatch.emitProgress(context.Background(), progressEvent{EventType: "turn_started", Turn: 1})
	assert.False(t, hit)
	assert.Contains(t, logs.String(), "progress sink disabled")

	// Allow same-origin HTTP matching EgressURL and redact token if transport error echoes it.
	logs.Reset()
	rSameOrigin := NewRunner(&Config{
		ProgressSinkURL: "http://egress.internal:8080/internal/v1/sandbox-progress/r1",
		EgressURL:       "http://egress.internal:8080",
		EgressToken:     tok,
	})
	rSameOrigin.HTTPClient = &http.Client{Transport: rt}
	rSameOrigin.Logger = &logs
	rSameOrigin.emitProgress(context.Background(), progressEvent{EventType: "turn_started", Turn: 1})
	assert.True(t, hit)
	assert.NotContains(t, logs.String(), tok)
	assert.Contains(t, logs.String(), "[REDACTED]")
}

type progressFakeExecutor struct {
	driverOut string
	statusOut string
	verifyErr error
}

func (f *progressFakeExecutor) Run(_ context.Context, _ string, _ []string, name string, args ...string) (string, error) {
	if name == "git" && len(args) > 0 && args[0] == "status" {
		return f.statusOut, nil
	}
	if name == "git" {
		return "", nil
	}
	if name == "agy" {
		return f.driverOut, nil
	}
	if name == "sh" && len(args) >= 2 && strings.Contains(args[1], "go test") {
		if f.verifyErr != nil {
			return "FAIL", f.verifyErr
		}
		return "ok", nil
	}
	return "", nil
}

func TestRunner_RunEmitsProgressLifecycleEvents(t *testing.T) {
	var (
		mu     sync.Mutex
		events []progressEvent
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var ev progressEvent
		require.NoError(t, json.NewDecoder(r.Body).Decode(&ev))
		mu.Lock()
		events = append(events, ev)
		mu.Unlock()
		w.WriteHeader(http.StatusAccepted)
	}))
	defer srv.Close()

	cfg := &Config{
		TaskName:          "task-progress",
		Objective:         "emit progress",
		OrchestrationMode: "external",
		PushMode:          "git",
		RepoURL:           "https://example.invalid/repo.git",
		BaseBranch:        "main",
		WorkingBranch:     "agent/task-progress",
		WorkspaceDir:      t.TempDir(),
		MaxIterations:     1,
		AgentDriver:       "agy",
		Model:             "gemini-test",
		VerifyCommand:     "go test -short ./...",
		ProgressSinkURL:   srv.URL,
		EgressToken:       "cvg1.task-progress.9999999999.abcd",
	}
	r := NewRunner(cfg)
	r.Exec = &progressFakeExecutor{
		driverOut: `{"type":"result","usage":{"input_tokens":200,"output_tokens":50,"cache_read_tokens":100}}` + "\n",
		statusOut: "M  pkg/a.go\n?? pkg/b.go\n",
		verifyErr: errors.New("test failed"),
	}

	_, err := r.Run(context.Background())
	require.ErrorIs(t, err, ErrMaxIterationsReached)

	mu.Lock()
	defer mu.Unlock()
	require.Len(t, events, 4)
	assert.Equal(t, "turn_started", events[0].EventType)
	assert.Equal(t, 1, events[0].Turn)

	assert.Equal(t, "budget_update", events[1].EventType)
	assert.Equal(t, int64(200), events[1].InputTokens)
	assert.Equal(t, int64(50), events[1].OutputTokens)
	require.NotNil(t, events[1].CacheReadRatio)
	assert.InDelta(t, 0.5, *events[1].CacheReadRatio, 0.001)

	assert.Equal(t, "files_touched", events[2].EventType)
	assert.Equal(t, 2, events[2].FilesTouchedCount)

	assert.Equal(t, "test_completed", events[3].EventType)
	assert.Equal(t, "go_test", events[3].CommandClass)
	require.NotNil(t, events[3].ExitCode)
	assert.Equal(t, 1, *events[3].ExitCode)
}
