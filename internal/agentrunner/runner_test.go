package agentrunner

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
)

type recordedCommand struct {
	Dir  string
	Env  []string
	Name string
	Args []string
}

type mockCommandExecutor struct {
	mu      sync.Mutex
	calls   []recordedCommand
	handler func(callIndex int, cmd recordedCommand) (string, error)
}

func (m *mockCommandExecutor) Run(_ context.Context, dir string, env []string, name string, args ...string) (string, error) {
	m.mu.Lock()
	cmd := recordedCommand{
		Dir:  dir,
		Env:  append([]string(nil), env...),
		Name: name,
		Args: append([]string(nil), args...),
	}
	idx := len(m.calls)
	m.calls = append(m.calls, cmd)
	handler := m.handler
	m.mu.Unlock()

	if handler != nil {
		return handler(idx, cmd)
	}
	return "", nil
}

func (m *mockCommandExecutor) Calls() []recordedCommand {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]recordedCommand, len(m.calls))
	copy(out, m.calls)
	return out
}

func TestLoadConfigFromEnv_DefaultsAndCustomValues(t *testing.T) {
	t.Run("defaults", func(t *testing.T) {
		env := map[string]string{
			"DIVERGE_TASK_NAME": "fix-checkout",
			"DIVERGE_OBJECTIVE": "Fix null pointer in checkout handler",
			"DIVERGE_REPO_URL":  "https://github.com/divergedev/shop.git",
		}
		cfg, err := LoadConfigFromEnv(func(k string) string { return env[k] })
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if cfg.TaskName != "fix-checkout" {
			t.Errorf("TaskName = %q, want %q", cfg.TaskName, "fix-checkout")
		}
		if cfg.TaskNamespace != DefaultTaskNamespace {
			t.Errorf("TaskNamespace = %q, want %q", cfg.TaskNamespace, DefaultTaskNamespace)
		}
		if cfg.BaseBranch != DefaultBaseBranch {
			t.Errorf("BaseBranch = %q, want %q", cfg.BaseBranch, DefaultBaseBranch)
		}
		if cfg.WorkingBranch != "agent/fix-checkout" {
			t.Errorf("WorkingBranch = %q, want %q", cfg.WorkingBranch, "agent/fix-checkout")
		}
		if !cfg.DraftPR {
			t.Errorf("DraftPR = %v, want true", cfg.DraftPR)
		}
		if cfg.GitHubAPIURL != DefaultGitHubAPIURL {
			t.Errorf("GitHubAPIURL = %q, want %q", cfg.GitHubAPIURL, DefaultGitHubAPIURL)
		}
		if cfg.GitLabAPIURL != DefaultGitLabAPIURL {
			t.Errorf("GitLabAPIURL = %q, want %q", cfg.GitLabAPIURL, DefaultGitLabAPIURL)
		}
		if cfg.MaxIterations != DefaultMaxIterations {
			t.Errorf("MaxIterations = %d, want %d", cfg.MaxIterations, DefaultMaxIterations)
		}
		if cfg.TokenFile != DefaultTokenFile {
			t.Errorf("TokenFile = %q, want %q", cfg.TokenFile, DefaultTokenFile)
		}
		if cfg.MCPURL != DefaultMCPURL {
			t.Errorf("MCPURL = %q, want %q", cfg.MCPURL, DefaultMCPURL)
		}
		if cfg.MeterURL != DefaultMeterURL {
			t.Errorf("MeterURL = %q, want %q", cfg.MeterURL, DefaultMeterURL)
		}
		if cfg.PreviewHeaderKey != DefaultPreviewHeaderKey {
			t.Errorf("PreviewHeaderKey = %q, want %q", cfg.PreviewHeaderKey, DefaultPreviewHeaderKey)
		}
		if cfg.WorkspaceDir != DefaultWorkspaceDir {
			t.Errorf("WorkspaceDir = %q, want %q", cfg.WorkspaceDir, DefaultWorkspaceDir)
		}
		if cfg.Model != DefaultModel {
			t.Errorf("Model = %q, want %q", cfg.Model, DefaultModel)
		}
		if cfg.TokensPerIteration != DefaultTokensPerIteration {
			t.Errorf("TokensPerIteration = %d, want %d", cfg.TokensPerIteration, DefaultTokensPerIteration)
		}
		if cfg.CostPerIterationUSD != DefaultCostPerIterationUSD {
			t.Errorf("CostPerIterationUSD = %v, want %v", cfg.CostPerIterationUSD, DefaultCostPerIterationUSD)
		}
	})

	t.Run("custom values", func(t *testing.T) {
		env := map[string]string{
			"DIVERGE_TASK_NAME":              "fix-auth",
			"DIVERGE_TASK_NAMESPACE":         "staging",
			"DIVERGE_OBJECTIVE":              "Harden JWT validation",
			"DIVERGE_REPO_URL":               "https://github.com/divergedev/auth.git",
			"DIVERGE_BASE_BRANCH":            "develop",
			"DIVERGE_WORKING_BRANCH":         "feat/jwt-hardening",
			"DIVERGE_BUDGET_USD":             "5.00",
			"DIVERGE_MAX_ITERATIONS":         "8",
			"DIVERGE_TOKEN_FILE":             "/tmp/custom-token",
			"DIVERGE_MCP_URL":                "http://localhost:8080/mcp",
			"DIVERGE_METER_URL":              "http://localhost:8080/api/v1/agenttask/meter",
			"DIVERGE_PREVIEW_URL":            "https://pr-42.preview.example.com/healthz",
			"DIVERGE_PREVIEW_HEADER_KEY":     "x-custom-env",
			"DIVERGE_PREVIEW_HEADER_VALUE":   "pr-42",
			"DIVERGE_WORKSPACE_DIR":          "/tmp/ws",
			"DIVERGE_AGENT_CMD":              "claude-code --fix",
			"DIVERGE_VERIFY_CMD":             "go test ./...",
			"DIVERGE_MODEL":                  "claude-3-5-sonnet",
			"DIVERGE_TOKENS_PER_ITERATION":   "4000",
			"DIVERGE_COST_PER_ITERATION_USD": "0.12",
			"DIVERGE_GUIDANCE":               "Avoid touching database migrations",
		}
		cfg, err := LoadConfigFromEnv(func(k string) string { return env[k] })
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if cfg.TaskNamespace != "staging" ||
			cfg.BaseBranch != "develop" ||
			cfg.WorkingBranch != "feat/jwt-hardening" ||
			cfg.BudgetUSD != "5.00" ||
			cfg.MaxIterations != 8 ||
			cfg.TokenFile != "/tmp/custom-token" ||
			cfg.PreviewURL != "https://pr-42.preview.example.com/healthz" ||
			cfg.PreviewHeaderKey != "x-custom-env" ||
			cfg.PreviewHeaderValue != "pr-42" ||
			cfg.WorkspaceDir != "/tmp/ws" ||
			cfg.AgentCommand != "claude-code --fix" ||
			cfg.VerifyCommand != "go test ./..." ||
			cfg.Model != "claude-3-5-sonnet" ||
			cfg.TokensPerIteration != 4000 ||
			cfg.CostPerIterationUSD != 0.12 ||
			cfg.Guidance != "Avoid touching database migrations" {
			t.Fatalf("unexpected custom config: %+v", cfg)
		}
	})

	t.Run("pushMode=none reads signed URLs from DIVERGE_SECRETS_DIR with env precedence", func(t *testing.T) {
		secDir := t.TempDir()
		if err := os.WriteFile(filepath.Join(secDir, "tarball_url"), []byte("https://storage.example/from-file.tar.gz\n"), 0600); err != nil {
			t.Fatalf("write tarball_url: %v", err)
		}
		if err := os.WriteFile(filepath.Join(secDir, "upload_patch_url"), []byte("https://storage.example/from-file.diff\n"), 0600); err != nil {
			t.Fatalf("write upload_patch_url: %v", err)
		}
		if err := os.WriteFile(filepath.Join(secDir, "upload_meta_url"), []byte("https://storage.example/from-file.json\n"), 0600); err != nil {
			t.Fatalf("write upload_meta_url: %v", err)
		}

		env := map[string]string{
			"DIVERGE_TASK_NAME":          "secretref-task",
			"DIVERGE_OBJECTIVE":          "Run via mounted SecretRef",
			"DIVERGE_ORCHESTRATION_MODE": "external",
			"DIVERGE_PUSH_MODE":          "none",
			"DIVERGE_SECRETS_DIR":        secDir,
		}
		cfg, err := LoadConfigFromEnv(func(k string) string { return env[k] })
		if err != nil {
			t.Fatalf("unexpected error reading mounted secret files: %v", err)
		}
		if cfg.TarballURL != "https://storage.example/from-file.tar.gz" {
			t.Errorf("TarballURL = %q", cfg.TarballURL)
		}
		if cfg.UploadPatchURL != "https://storage.example/from-file.diff" {
			t.Errorf("UploadPatchURL = %q", cfg.UploadPatchURL)
		}
		if cfg.UploadMetaURL != "https://storage.example/from-file.json" {
			t.Errorf("UploadMetaURL = %q", cfg.UploadMetaURL)
		}

		env["DIVERGE_TARBALL_URL"] = "https://storage.example/from-env.tar.gz"
		cfg, err = LoadConfigFromEnv(func(k string) string { return env[k] })
		if err != nil {
			t.Fatalf("unexpected error with env override: %v", err)
		}
		if cfg.TarballURL != "https://storage.example/from-env.tar.gz" {
			t.Errorf("TarballURL override = %q, want env override", cfg.TarballURL)
		}
	})

	t.Run("missing required fields", func(t *testing.T) {
		cases := []struct {
			name string
			env  map[string]string
		}{
			{
				name: "missing task name",
				env: map[string]string{
					"DIVERGE_OBJECTIVE": "fix bug",
					"DIVERGE_REPO_URL":  "https://github.com/org/repo.git",
				},
			},
			{
				name: "missing objective",
				env: map[string]string{
					"DIVERGE_TASK_NAME": "task-1",
					"DIVERGE_REPO_URL":  "https://github.com/org/repo.git",
				},
			},
			{
				name: "missing repo url",
				env: map[string]string{
					"DIVERGE_TASK_NAME": "task-1",
					"DIVERGE_OBJECTIVE": "fix bug",
				},
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				if _, err := LoadConfigFromEnv(func(k string) string { return tc.env[k] }); err == nil {
					t.Fatalf("expected error for %s, got nil", tc.name)
				}
			})
		}
	})
}

func writeTempToken(t *testing.T, token string) string {
	t.Helper()
	dir := t.TempDir()
	p := filepath.Join(dir, "token")
	if err := os.WriteFile(p, []byte(token+"\n"), 0600); err != nil {
		t.Fatalf("write temp token: %v", err)
	}
	return p
}

func TestRunner_Run_HappyPathIteration1(t *testing.T) {
	t.Setenv("DIVERGE_MACAROON_TOKEN", "")
	tokenPath := writeTempToken(t, "macaroon-secret-token-123")

	var (
		gotAuthHeader string
		gotMeterReq   MeterRequest
		previewHits   int
		gotPreviewEnv string
	)

	meterSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuthHeader = r.Header.Get("Authorization")
		if err := json.NewDecoder(r.Body).Decode(&gotMeterReq); err != nil {
			t.Errorf("decode meter req: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(MeterResponse{
			Allowed:         true,
			Suspended:       false,
			TotalTokensUsed: 2500,
			TotalCostUSD:    0.05,
		})
	}))
	defer meterSrv.Close()

	previewSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		previewHits++
		gotPreviewEnv = r.Header.Get("x-diverge-env")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	}))
	defer previewSrv.Close()

	mockExec := &mockCommandExecutor{
		handler: func(_ int, cmd recordedCommand) (string, error) {
			if cmd.Name == "git" && len(cmd.Args) >= 1 && cmd.Args[0] == "status" {
				return " M pkg/checkout/handler.go\n", nil
			}
			return "", nil
		},
	}

	cfg := &Config{
		TaskName:            "fix-checkout",
		TaskNamespace:       "default",
		Objective:           "Fix nil pointer in checkout",
		RepoURL:             "https://github.com/divergedev/shop.git",
		BaseBranch:          "main",
		WorkingBranch:       "agent/fix-checkout",
		MaxIterations:       3,
		TokenFile:           tokenPath,
		MCPURL:              "http://diverge-server.diverge-system.svc:8080/mcp",
		MeterURL:            meterSrv.URL,
		PreviewURL:          previewSrv.URL,
		PreviewHeaderKey:    "x-diverge-env",
		PreviewHeaderValue:  "pr-fix-checkout",
		WorkspaceDir:        "/workspace/shop",
		AgentCommand:        "run-agent-step",
		VerifyCommand:       "go test ./...",
		Model:               "claude-3-7-sonnet",
		TokensPerIteration:  2500,
		CostPerIterationUSD: 0.05,
	}

	var logBuf bytes.Buffer
	runner := &Runner{
		Config:     cfg,
		Exec:       mockExec,
		HTTPClient: meterSrv.Client(),
		Logger:     &logBuf,
	}

	res, err := runner.Run(context.Background())
	if err != nil {
		t.Fatalf("Runner.Run returned unexpected error: %v", err)
	}
	if !res.Succeeded || res.Iterations != 1 || !res.Committed {
		t.Fatalf("unexpected RunResult: %+v", res)
	}
	if res.WorkingBranch != "agent/fix-checkout" || res.TotalTokensUsed != 2500 || res.TotalCostUSD != 0.05 {
		t.Fatalf("unexpected RunResult metrics: %+v", res)
	}

	if gotAuthHeader != "Bearer macaroon-secret-token-123" {
		t.Errorf("Authorization header = %q, want %q", gotAuthHeader, "Bearer macaroon-secret-token-123")
	}
	if gotMeterReq.Model != "claude-3-7-sonnet" || gotMeterReq.TokensUsed != 2500 || gotMeterReq.CostUSD != 0.05 {
		t.Errorf("unexpected MeterRequest: %+v", gotMeterReq)
	}
	if previewHits != 1 || gotPreviewEnv != "pr-fix-checkout" {
		t.Errorf("previewHits = %d, gotPreviewEnv = %q", previewHits, gotPreviewEnv)
	}

	calls := mockExec.Calls()
	if len(calls) != 8 {
		t.Fatalf("expected 8 command executions, got %d: %+v", len(calls), calls)
	}

	// 0: git clone
	if calls[0].Name != "git" || strings.Join(calls[0].Args, " ") != "clone --depth=50 --branch main https://github.com/divergedev/shop.git /workspace/shop" {
		t.Errorf("unexpected clone call: %+v", calls[0])
	}
	// 1: git checkout -B
	if calls[1].Name != "git" || calls[1].Dir != "/workspace/shop" || strings.Join(calls[1].Args, " ") != "checkout -B agent/fix-checkout" {
		t.Errorf("unexpected checkout call: %+v", calls[1])
	}
	// 2: agent command
	if calls[2].Name != "sh" || strings.Join(calls[2].Args, " ") != "-c run-agent-step" {
		t.Errorf("unexpected agent call: %+v", calls[2])
	}
	// 3: verify command
	if calls[3].Name != "sh" || strings.Join(calls[3].Args, " ") != "-c go test ./..." {
		t.Errorf("unexpected verify call: %+v", calls[3])
	}
	// 4: git status --porcelain
	if calls[4].Name != "git" || strings.Join(calls[4].Args, " ") != "status --porcelain" {
		t.Errorf("unexpected status call: %+v", calls[4])
	}
	// 5: git add -A
	if calls[5].Name != "git" || strings.Join(calls[5].Args, " ") != "add -A" {
		t.Errorf("unexpected add call: %+v", calls[5])
	}
	// 6: git commit -m
	if calls[6].Name != "git" || strings.Join(calls[6].Args, " ") != "commit -m fix(fix-checkout): Fix nil pointer in checkout" {
		t.Errorf("unexpected commit call: %+v", calls[6])
	}
	// 7: git push -u origin agent/fix-checkout
	if calls[7].Name != "git" || strings.Join(calls[7].Args, " ") != "push -u origin agent/fix-checkout" {
		t.Errorf("unexpected push call: %+v", calls[7])
	}
}

func TestRunner_Run_MultiIterationRecovery(t *testing.T) {
	t.Setenv("DIVERGE_MACAROON_TOKEN", "inline-macaroon-token")

	var meterCalls int
	meterSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		meterCalls++
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(MeterResponse{
			Allowed:         true,
			Suspended:       false,
			TotalTokensUsed: int64(meterCalls) * 2500,
			TotalCostUSD:    float64(meterCalls) * 0.05,
		})
	}))
	defer meterSrv.Close()

	var verifyAttempts int
	mockExec := &mockCommandExecutor{
		handler: func(_ int, cmd recordedCommand) (string, error) {
			if cmd.Name == "sh" && len(cmd.Args) == 2 && cmd.Args[1] == "go test ./..." {
				verifyAttempts++
				if verifyAttempts == 1 {
					return "FAIL: TestCheckout", errors.New("exit status 1")
				}
				return "PASS", nil
			}
			if cmd.Name == "git" && len(cmd.Args) >= 1 && cmd.Args[0] == "status" {
				return " M handler.go\n", nil
			}
			return "", nil
		},
	}

	cfg := &Config{
		TaskName:            "fix-retry",
		TaskNamespace:       "default",
		Objective:           "Retry until tests pass",
		RepoURL:             "https://github.com/divergedev/shop.git",
		BaseBranch:          "main",
		WorkingBranch:       "agent/fix-retry",
		MaxIterations:       4,
		MeterURL:            meterSrv.URL,
		WorkspaceDir:        "/workspace/shop",
		AgentCommand:        "apply-patch",
		VerifyCommand:       "go test ./...",
		Model:               "claude-3-7-sonnet",
		TokensPerIteration:  2500,
		CostPerIterationUSD: 0.05,
	}

	runner := &Runner{
		Config:     cfg,
		Exec:       mockExec,
		HTTPClient: meterSrv.Client(),
		Logger:     &bytes.Buffer{},
	}

	res, err := runner.Run(context.Background())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !res.Succeeded || res.Iterations != 2 || !res.Committed {
		t.Fatalf("expected success on iteration 2, got: %+v", res)
	}
	if meterCalls != 2 || verifyAttempts != 2 {
		t.Fatalf("meterCalls = %d, verifyAttempts = %d; want 2 each", meterCalls, verifyAttempts)
	}
	if res.TotalTokensUsed != 5000 || res.TotalCostUSD != 0.10 {
		t.Fatalf("unexpected accumulated usage: %+v", res)
	}
}

func TestRunner_Run_HaltsOnBudgetExceeded(t *testing.T) {
	t.Setenv("DIVERGE_MACAROON_TOKEN", "inline-macaroon-token")

	meterSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusTooManyRequests)
		_ = json.NewEncoder(w).Encode(MeterResponse{
			Allowed:         false,
			Suspended:       true,
			Reason:          "budget exceeded",
			TotalTokensUsed: 12500,
			TotalCostUSD:    1.05,
		})
	}))
	defer meterSrv.Close()

	mockExec := &mockCommandExecutor{}

	cfg := &Config{
		TaskName:            "fix-budget",
		TaskNamespace:       "default",
		Objective:           "Test budget guardrail",
		RepoURL:             "https://github.com/divergedev/shop.git",
		BaseBranch:          "main",
		WorkingBranch:       "agent/fix-budget",
		MaxIterations:       5,
		MeterURL:            meterSrv.URL,
		WorkspaceDir:        "/workspace/shop",
		AgentCommand:        "should-not-run",
		VerifyCommand:       "should-not-run",
		Model:               "claude-3-7-sonnet",
		TokensPerIteration:  2500,
		CostPerIterationUSD: 0.05,
	}

	runner := &Runner{
		Config:     cfg,
		Exec:       mockExec,
		HTTPClient: meterSrv.Client(),
		Logger:     &bytes.Buffer{},
	}

	res, err := runner.Run(context.Background())
	if !errors.Is(err, ErrBudgetExceeded) {
		t.Fatalf("expected ErrBudgetExceeded, got: %v", err)
	}
	if res == nil || res.Succeeded || res.Iterations != 1 {
		t.Fatalf("unexpected result on budget exceeded: %+v", res)
	}

	// Only git clone and git checkout should have executed; agent command must NOT run.
	calls := mockExec.Calls()
	if len(calls) != 2 {
		t.Fatalf("expected only 2 git setup calls before budget halt, got %d: %+v", len(calls), calls)
	}
}

func TestRunner_Run_HaltsOnModelDisallowed(t *testing.T) {
	t.Setenv("DIVERGE_MACAROON_TOKEN", "inline-macaroon-token")

	meterSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		_ = json.NewEncoder(w).Encode(MeterResponse{
			Allowed:   false,
			Suspended: false,
			Reason:    `model "gpt-5-ultra" is not allowed`,
		})
	}))
	defer meterSrv.Close()

	mockExec := &mockCommandExecutor{}

	cfg := &Config{
		TaskName:            "fix-model",
		TaskNamespace:       "default",
		Objective:           "Test model caveat enforcement",
		RepoURL:             "https://github.com/divergedev/shop.git",
		BaseBranch:          "main",
		WorkingBranch:       "agent/fix-model",
		MaxIterations:       5,
		MeterURL:            meterSrv.URL,
		WorkspaceDir:        "/workspace/shop",
		AgentCommand:        "should-not-run",
		VerifyCommand:       "should-not-run",
		Model:               "gpt-5-ultra",
		TokensPerIteration:  2500,
		CostPerIterationUSD: 0.05,
	}

	runner := &Runner{
		Config:     cfg,
		Exec:       mockExec,
		HTTPClient: meterSrv.Client(),
		Logger:     &bytes.Buffer{},
	}

	_, err := runner.Run(context.Background())
	if !errors.Is(err, ErrModelDisallowed) {
		t.Fatalf("expected ErrModelDisallowed, got: %v", err)
	}

	calls := mockExec.Calls()
	if len(calls) != 2 {
		t.Fatalf("expected only 2 git setup calls before model halt, got %d: %+v", len(calls), calls)
	}
}

func TestRunner_CheckPreviewHealth_StatusCodes(t *testing.T) {
	cases := []struct {
		name       string
		statusCode int
		wantErr    bool
	}{
		{name: "200 OK passes", statusCode: http.StatusOK, wantErr: false},
		{name: "302 Found passes", statusCode: http.StatusFound, wantErr: false},
		{name: "401 Unauthorized fails", statusCode: http.StatusUnauthorized, wantErr: true},
		{name: "403 Forbidden fails", statusCode: http.StatusForbidden, wantErr: true},
		{name: "404 Not Found fails", statusCode: http.StatusNotFound, wantErr: true},
		{name: "500 Internal Server Error fails", statusCode: http.StatusInternalServerError, wantErr: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var gotHeader string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				gotHeader = r.Header.Get("x-diverge-env")
				if tc.statusCode == http.StatusFound {
					w.Header().Set("Location", "/login")
				}
				w.WriteHeader(tc.statusCode)
			}))
			defer srv.Close()

			client := srv.Client()
			client.CheckRedirect = func(_ *http.Request, _ []*http.Request) error {
				return http.ErrUseLastResponse
			}

			runner := &Runner{
				Config: &Config{
					PreviewURL:         srv.URL,
					PreviewHeaderKey:   "x-diverge-env",
					PreviewHeaderValue: "pr-99",
				},
				HTTPClient: client,
			}

			err := runner.CheckPreviewHealth(context.Background())
			if tc.wantErr && err == nil {
				t.Fatalf("expected error for HTTP %d, got nil", tc.statusCode)
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("unexpected error for HTTP %d: %v", tc.statusCode, err)
			}
			if gotHeader != "pr-99" {
				t.Errorf("got header %q, want %q", gotHeader, "pr-99")
			}
		})
	}
}

func TestRunner_Run_VerifyCommandReceivesPreviewHeaderEnv(t *testing.T) {
	t.Setenv("DIVERGE_MACAROON_TOKEN", "inline-macaroon-token")

	meterSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(MeterResponse{
			Allowed:         true,
			TotalTokensUsed: 2500,
			TotalCostUSD:    0.05,
		})
	}))
	defer meterSrv.Close()

	previewSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer previewSrv.Close()

	mockExec := &mockCommandExecutor{}
	cfg := &Config{
		TaskName:            "verify-env-test",
		TaskNamespace:       "default",
		Objective:           "Verify env vars",
		RepoURL:             "https://github.com/divergedev/shop.git",
		BaseBranch:          "main",
		WorkingBranch:       "agent/verify-env-test",
		MaxIterations:       1,
		MeterURL:            meterSrv.URL,
		PreviewURL:          previewSrv.URL,
		PreviewHeaderKey:    "x-custom-env",
		PreviewHeaderValue:  "pr-verify-1",
		WorkspaceDir:        "/workspace/shop",
		VerifyCommand:       "./scripts/verify.sh",
		Model:               "claude-3-7-sonnet",
		TokensPerIteration:  2500,
		CostPerIterationUSD: 0.05,
	}

	runner := &Runner{
		Config:     cfg,
		Exec:       mockExec,
		HTTPClient: meterSrv.Client(),
		Logger:     &bytes.Buffer{},
	}

	res, err := runner.Run(context.Background())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !res.Succeeded {
		t.Fatalf("expected succeeded result, got %+v", res)
	}

	calls := mockExec.Calls()
	var verifyCall *recordedCommand
	for i := range calls {
		if calls[i].Name == "sh" && len(calls[i].Args) == 2 && calls[i].Args[1] == "./scripts/verify.sh" {
			verifyCall = &calls[i]
			break
		}
	}
	if verifyCall == nil {
		t.Fatalf("expected verify command call, got calls: %+v", calls)
	}

	envJoined := strings.Join(verifyCall.Env, "\n")
	for _, expected := range []string{
		"DIVERGE_PREVIEW_URL=" + previewSrv.URL,
		"DIVERGE_PREVIEW_HEADER_KEY=x-custom-env",
		"DIVERGE_PREVIEW_HEADER_VALUE=pr-verify-1",
	} {
		if !strings.Contains(envJoined, expected) {
			t.Errorf("verify command env %v missing %q", verifyCall.Env, expected)
		}
	}
}

func TestRunner_Run_TokenRotationAndLiveGuidance(t *testing.T) {
	t.Setenv("DIVERGE_MACAROON_TOKEN", "")
	tokenPath := writeTempToken(t, "token-v1")
	workspaceDir := t.TempDir()

	var (
		meterCalls  int
		authHeaders []string
		meterReqs   []MeterRequest
	)

	meterSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		meterCalls++
		authHeaders = append(authHeaders, r.Header.Get("Authorization"))
		var req MeterRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("decode meter req: %v", err)
		}
		meterReqs = append(meterReqs, req)

		guidance := ""
		if meterCalls == 2 {
			guidance = "Switch to mock Redis client"
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(MeterResponse{
			Allowed:         true,
			TotalTokensUsed: int64(meterCalls) * 2500,
			TotalCostUSD:    float64(meterCalls) * 0.05,
			Iteration:       int32(meterCalls),
			MaxIterations:   3,
			Guidance:        guidance,
		})
	}))
	defer meterSrv.Close()

	var verifyAttempts int
	mockExec := &mockCommandExecutor{
		handler: func(_ int, cmd recordedCommand) (string, error) {
			if cmd.Name == "sh" && len(cmd.Args) == 2 && cmd.Args[1] == "go test ./..." {
				verifyAttempts++
				if verifyAttempts == 1 {
					// Simulate token rotation on disk between iteration 1 and iteration 2
					_ = os.WriteFile(tokenPath, []byte("token-v2\n"), 0600)
					return "FAIL", errors.New("exit status 1")
				}
				return "PASS", nil
			}
			return "", nil
		},
	}

	cfg := &Config{
		TaskName:            "rotate-task",
		TaskNamespace:       "default",
		Objective:           "Test live token rotation and guidance",
		RepoURL:             "https://github.com/divergedev/shop.git",
		BaseBranch:          "main",
		WorkingBranch:       "agent/rotate-task",
		MaxIterations:       3,
		TokenFile:           tokenPath,
		MeterURL:            meterSrv.URL,
		WorkspaceDir:        workspaceDir,
		AgentCommand:        "run-agent",
		VerifyCommand:       "go test ./...",
		Model:               "claude-sonnet-4-20250514",
		TokensPerIteration:  2500,
		CostPerIterationUSD: 0.05,
	}

	runner := &Runner{
		Config:     cfg,
		Exec:       mockExec,
		HTTPClient: meterSrv.Client(),
		Logger:     &bytes.Buffer{},
	}

	res, err := runner.Run(context.Background())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !res.Succeeded || res.Iterations != 2 {
		t.Fatalf("expected success on iteration 2, got %+v", res)
	}
	if len(authHeaders) != 2 || authHeaders[0] != "Bearer token-v1" || authHeaders[1] != "Bearer token-v2" {
		t.Fatalf("expected rotated auth headers [Bearer token-v1, Bearer token-v2], got %v", authHeaders)
	}
	if !strings.HasPrefix(meterReqs[0].RequestID, "rotate-task-") || !strings.HasSuffix(meterReqs[0].RequestID, "-iter-1") || len(meterReqs[0].RequestID) != len("rotate-task-")+32+len("-iter-1") || meterReqs[0].Iteration != 1 {
		t.Errorf("unexpected iter 1 meter req: %+v", meterReqs[0])
	}
	expectedIter2ReqID := strings.TrimSuffix(meterReqs[0].RequestID, "-iter-1") + "-iter-2"
	if meterReqs[1].RequestID != expectedIter2ReqID || meterReqs[1].Iteration != 2 {
		t.Errorf("unexpected iter 2 meter req: %+v (want RequestID %q)", meterReqs[1], expectedIter2ReqID)
	}

	// Verify live guidance was written to .diverge-guidance.md and passed in DIVERGE_GUIDANCE on iteration 2
	guidanceData, err := os.ReadFile(filepath.Join(workspaceDir, ".diverge-guidance.md"))
	if err != nil {
		t.Fatalf("expected .diverge-guidance.md to be written: %v", err)
	}
	if strings.TrimSpace(string(guidanceData)) != "Switch to mock Redis client" {
		t.Errorf("unexpected guidance file content: %q", string(guidanceData))
	}
}

func TestRunner_Run_CreatesGitHubDraftPRAndReportsPRURL(t *testing.T) {
	t.Setenv("DIVERGE_MACAROON_TOKEN", "inline-macaroon-token")

	var (
		meterReqs       []MeterRequest
		ghPRBody        map[string]any
		ghAuth          string
		pushExecuted    bool
		pushBeforePRReq bool
		prRequestsCount int
	)

	meterSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req MeterRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("decode meter req: %v", err)
		}
		meterReqs = append(meterReqs, req)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(MeterResponse{
			Allowed:         true,
			TotalTokensUsed: 2500,
			TotalCostUSD:    0.05,
			PRURL:           req.PRURL,
		})
	}))
	defer meterSrv.Close()

	ghSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		prRequestsCount++
		pushBeforePRReq = pushExecuted
		if r.Method != http.MethodPost || r.URL.Path != "/repos/divergedev/shop/pulls" {
			t.Errorf("unexpected GitHub request: %s %s", r.Method, r.URL.Path)
		}
		ghAuth = r.Header.Get("Authorization")
		if err := json.NewDecoder(r.Body).Decode(&ghPRBody); err != nil {
			t.Errorf("decode gh pr body: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"html_url": "https://github.com/divergedev/shop/pull/42",
		})
	}))
	defer ghSrv.Close()

	mockExec := &mockCommandExecutor{
		handler: func(_ int, cmd recordedCommand) (string, error) {
			if cmd.Name == "git" && len(cmd.Args) >= 1 && cmd.Args[0] == "status" {
				return " M pkg/checkout/handler.go\n", nil
			}
			if cmd.Name == "git" && len(cmd.Args) >= 1 && cmd.Args[0] == "push" {
				pushExecuted = true
			}
			return "", nil
		},
	}

	cfg := &Config{
		TaskName:            "fix-checkout",
		TaskNamespace:       "default",
		Objective:           "Fix nil pointer in checkout",
		RepoURL:             "https://github.com/divergedev/shop.git",
		BaseBranch:          "main",
		WorkingBranch:       "agent/fix-checkout",
		DraftPR:             true,
		SCMToken:            "ghs_test_token_123",
		GitHubAPIURL:        ghSrv.URL,
		MaxIterations:       2,
		MeterURL:            meterSrv.URL,
		WorkspaceDir:        "/workspace/shop",
		AgentCommand:        "run-agent-step",
		VerifyCommand:       "go test ./...",
		Model:               "claude-3-7-sonnet",
		TokensPerIteration:  2500,
		CostPerIterationUSD: 0.05,
	}

	runner := &Runner{
		Config:     cfg,
		Exec:       mockExec,
		HTTPClient: meterSrv.Client(),
		Logger:     &bytes.Buffer{},
	}

	res, err := runner.Run(context.Background())
	if err != nil {
		t.Fatalf("Runner.Run returned unexpected error: %v", err)
	}
	if !res.Succeeded || !res.Committed || res.PRURL != "https://github.com/divergedev/shop/pull/42" {
		t.Fatalf("unexpected RunResult: %+v", res)
	}
	if !pushExecuted || !pushBeforePRReq || prRequestsCount != 1 {
		t.Fatalf("expected git push before 1 PR request; pushExecuted=%v pushBeforePRReq=%v prRequestsCount=%d", pushExecuted, pushBeforePRReq, prRequestsCount)
	}
	calls := mockExec.Calls()
	var pushCall *recordedCommand
	for i := range calls {
		if calls[i].Name == "git" && len(calls[i].Args) > 0 && calls[i].Args[0] == "push" {
			pushCall = &calls[i]
			break
		}
	}
	if pushCall == nil || !strings.Contains(strings.Join(pushCall.Env, "\n"), "GIT_CONFIG_KEY_0=http.extraHeader") {
		t.Errorf("expected git push to receive GIT_CONFIG_KEY_0=http.extraHeader, got: %+v", pushCall)
	}
	if ghAuth != "Bearer ghs_test_token_123" {
		t.Errorf("ghAuth = %q, want %q", ghAuth, "Bearer ghs_test_token_123")
	}
	if ghPRBody["draft"] != true || ghPRBody["head"] != "agent/fix-checkout" || ghPRBody["base"] != "main" {
		t.Errorf("unexpected GitHub PR payload: %+v", ghPRBody)
	}
	if len(meterReqs) != 2 {
		t.Fatalf("expected 2 meter requests (iteration + PRURL report), got %d: %+v", len(meterReqs), meterReqs)
	}
	if meterReqs[1].PRURL != "https://github.com/divergedev/shop/pull/42" || meterReqs[1].TokensUsed != 0 || meterReqs[1].CostUSD != 0 {
		t.Errorf("unexpected PRURL meter report: %+v", meterReqs[1])
	}

	t.Run("push failure prevents PR creation", func(t *testing.T) {
		var prHit bool
		failGHSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			prHit = true
			w.WriteHeader(http.StatusCreated)
		}))
		defer failGHSrv.Close()

		failExec := &mockCommandExecutor{
			handler: func(_ int, cmd recordedCommand) (string, error) {
				if cmd.Name == "git" && len(cmd.Args) >= 1 && cmd.Args[0] == "status" {
					return " M pkg/checkout/handler.go\n", nil
				}
				if cmd.Name == "git" && len(cmd.Args) >= 1 && cmd.Args[0] == "push" {
					return "remote rejected", errors.New("exit status 1")
				}
				return "", nil
			},
		}

		failCfg := *cfg
		failCfg.GitHubAPIURL = failGHSrv.URL
		failRunner := &Runner{
			Config:     &failCfg,
			Exec:       failExec,
			HTTPClient: meterSrv.Client(),
			Logger:     &bytes.Buffer{},
		}

		failRes, failErr := failRunner.Run(context.Background())
		if failErr == nil || !strings.Contains(failErr.Error(), "git push") {
			t.Fatalf("expected git push error, got: %v", failErr)
		}
		if failRes == nil || failRes.Succeeded {
			t.Fatalf("expected failed RunResult, got: %+v", failRes)
		}
		if prHit {
			t.Errorf("expected no PR request when git push fails")
		}
	})
}

func TestRunner_CreatePullRequest_GitLabAndIdempotentGitHub422(t *testing.T) {
	t.Run("gitlab draft merge request", func(t *testing.T) {
		var (
			glPath  string
			glToken string
			glBody  map[string]any
		)
		glSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			glPath = r.URL.EscapedPath()
			glToken = r.Header.Get("PRIVATE-TOKEN")
			_ = json.NewDecoder(r.Body).Decode(&glBody)
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"web_url": "https://gitlab.com/divergedev/sub/shop/-/merge_requests/19",
			})
		}))
		defer glSrv.Close()

		runner := &Runner{
			Config: &Config{
				TaskName:      "fix-gl",
				Objective:     "Fix GitLab pipeline",
				RepoURL:       "git@gitlab.com:divergedev/sub/shop.git",
				BaseBranch:    "main",
				WorkingBranch: "agent/fix-gl",
				DraftPR:       true,
				GitLabToken:   "glpat-secret",
				GitLabAPIURL:  glSrv.URL + "/api/v4",
			},
			HTTPClient: glSrv.Client(),
		}

		prURL, err := runner.CreatePullRequest(context.Background())
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if prURL != "https://gitlab.com/divergedev/sub/shop/-/merge_requests/19" {
			t.Errorf("prURL = %q", prURL)
		}
		if glPath != "/api/v4/projects/divergedev%2Fsub%2Fshop/merge_requests" {
			t.Errorf("glPath = %q", glPath)
		}
		if glToken != "glpat-secret" {
			t.Errorf("glToken = %q", glToken)
		}
		if glBody["title"] != "Draft: fix(fix-gl): Fix GitLab pipeline" {
			t.Errorf("unexpected title: %v", glBody["title"])
		}
	})

	t.Run("gitlab 409 existing MR fallback", func(t *testing.T) {
		glSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodPost {
				w.WriteHeader(http.StatusConflict)
				_, _ = w.Write([]byte(`{"message":["Another open merge request already exists for this source branch: !19"]}`))
				return
			}
			if r.Method == http.MethodGet && r.URL.EscapedPath() == "/api/v4/projects/divergedev%2Fshop/merge_requests" {
				q := r.URL.Query()
				if q.Get("source_branch") != "agent/fix-gl-existing" || q.Get("target_branch") != "main" || q.Get("state") != "opened" {
					t.Errorf("unexpected GitLab MR lookup query: %s", r.URL.RawQuery)
					w.WriteHeader(http.StatusNotFound)
					return
				}
				w.WriteHeader(http.StatusOK)
				_ = json.NewEncoder(w).Encode([]map[string]any{
					{"web_url": "https://gitlab.com/divergedev/shop/-/merge_requests/19"},
				})
				return
			}
			w.WriteHeader(http.StatusNotFound)
		}))
		defer glSrv.Close()

		runner := &Runner{
			Config: &Config{
				TaskName:      "fix-gl-existing",
				Objective:     "Reuse existing GitLab MR",
				RepoURL:       "https://gitlab.com/divergedev/shop.git",
				BaseBranch:    "main",
				WorkingBranch: "agent/fix-gl-existing",
				DraftPR:       true,
				SCMToken:      "glpat-secret",
				GitLabAPIURL:  glSrv.URL + "/api/v4",
			},
			HTTPClient: glSrv.Client(),
		}

		prURL, err := runner.CreatePullRequest(context.Background())
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if prURL != "https://gitlab.com/divergedev/shop/-/merge_requests/19" {
			t.Errorf("prURL = %q, want %q", prURL, "https://gitlab.com/divergedev/shop/-/merge_requests/19")
		}
	})

	t.Run("github 422 existing PR fallback", func(t *testing.T) {
		ghSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodPost {
				w.WriteHeader(http.StatusUnprocessableEntity)
				_, _ = w.Write([]byte(`{"message":"Validation Failed","errors":[{"message":"A pull request already exists"}]}`))
				return
			}
			if r.Method == http.MethodGet && r.URL.Path == "/repos/divergedev/shop/pulls" {
				q := r.URL.Query()
				if q.Get("head") != "divergedev:agent/fix-existing" || q.Get("base") != "main" || q.Get("state") != "open" {
					t.Errorf("unexpected pulls query: %s", r.URL.RawQuery)
					w.WriteHeader(http.StatusNotFound)
					return
				}
				w.WriteHeader(http.StatusOK)
				_ = json.NewEncoder(w).Encode([]map[string]any{
					{"html_url": "https://github.com/divergedev/shop/pull/88"},
				})
				return
			}
			w.WriteHeader(http.StatusNotFound)
		}))
		defer ghSrv.Close()

		runner := &Runner{
			Config: &Config{
				TaskName:      "fix-existing",
				Objective:     "Reuse existing PR",
				RepoURL:       "https://github.com/divergedev/shop.git",
				BaseBranch:    "main",
				WorkingBranch: "agent/fix-existing",
				DraftPR:       false,
				SCMToken:      "ghs_token",
				GitHubAPIURL:  ghSrv.URL,
			},
			HTTPClient: ghSrv.Client(),
		}

		prURL, err := runner.CreatePullRequest(context.Background())
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if prURL != "https://github.com/divergedev/shop/pull/88" {
			t.Errorf("prURL = %q, want %q", prURL, "https://github.com/divergedev/shop/pull/88")
		}
	})

	t.Run("github.com ignores custom GitLabAPIURL and refuses self-hosted without explicit API URL", func(t *testing.T) {
		ghSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"html_url": "https://github.com/divergedev/shop/pull/99",
			})
		}))
		defer ghSrv.Close()

		runner := &Runner{
			Config: &Config{
				TaskName:      "fix-gh-routing",
				Objective:     "Always route github.com to GitHub",
				RepoURL:       "https://github.com/divergedev/shop.git",
				BaseBranch:    "main",
				WorkingBranch: "agent/fix-gh-routing",
				DraftPR:       true,
				GitHubToken:   "ghs_token",
				GitLabToken:   "glpat_should_not_be_used",
				GitHubAPIURL:  ghSrv.URL,
				GitLabAPIURL:  "https://gitlab.internal.example.com/api/v4",
			},
			HTTPClient: ghSrv.Client(),
		}

		prURL, err := runner.CreatePullRequest(context.Background())
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if prURL != "https://github.com/divergedev/shop/pull/99" {
			t.Errorf("prURL = %q, want %q", prURL, "https://github.com/divergedev/shop/pull/99")
		}

		selfHostedGH := &Runner{
			Config: &Config{
				TaskName:      "fix-ghe",
				Objective:     "Reject default API URL for self-hosted GitHub",
				RepoURL:       "https://ghe.internal.example.com/divergedev/shop.git",
				BaseBranch:    "main",
				WorkingBranch: "agent/fix-ghe",
				SCMToken:      "ghs_token",
				GitHubAPIURL:  DefaultGitHubAPIURL,
			},
		}
		if _, err := selfHostedGH.CreatePullRequest(context.Background()); err == nil {
			t.Errorf("expected error when sending self-hosted repo SCM token to default GitHub API")
		}

		selfHostedGL := &Runner{
			Config: &Config{
				TaskName:      "fix-self-gl",
				Objective:     "Reject default API URL for self-hosted GitLab",
				RepoURL:       "https://gitlab.internal.example.com/divergedev/shop.git",
				BaseBranch:    "main",
				WorkingBranch: "agent/fix-self-gl",
				SCMToken:      "glpat_token",
				GitLabAPIURL:  DefaultGitLabAPIURL,
			},
		}
		if _, err := selfHostedGL.CreatePullRequest(context.Background()); err == nil {
			t.Errorf("expected error when sending self-hosted GitLab repo SCM token to default GitLab API")
		}
	})
}

func makeTestTarGz(t *testing.T, files map[string]string, extraEntries []struct {
	name     string
	typeflag byte
}) []byte {
	t.Helper()
	var buf bytes.Buffer
	gzw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gzw)
	for name, content := range files {
		if err := tw.WriteHeader(&tar.Header{
			Name:     name,
			Mode:     0644,
			Size:     int64(len(content)),
			Typeflag: tar.TypeReg,
		}); err != nil {
			t.Fatalf("write header %s: %v", name, err)
		}
		if _, err := tw.Write([]byte(content)); err != nil {
			t.Fatalf("write body %s: %v", name, err)
		}
	}
	for _, extra := range extraEntries {
		if err := tw.WriteHeader(&tar.Header{
			Name:     extra.name,
			Mode:     0644,
			Typeflag: extra.typeflag,
		}); err != nil {
			t.Fatalf("write extra header %s: %v", extra.name, err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("close tar: %v", err)
	}
	if err := gzw.Close(); err != nil {
		t.Fatalf("close gzip: %v", err)
	}
	return buf.Bytes()
}

func TestLoadConfigFromEnv_PushModeNoneAndExternal(t *testing.T) {
	env := map[string]string{
		"DIVERGE_TASK_NAME":          "factory-t1",
		"DIVERGE_OBJECTIVE":          "Clean unused var",
		"DIVERGE_ORCHESTRATION_MODE": "external",
		"DIVERGE_PUSH_MODE":          "none",
		"DIVERGE_TARBALL_URL":        "https://storage.googleapis.com/b/base.tar.gz",
		"DIVERGE_BASE_SHA":           "sha123",
		"DIVERGE_UPLOAD_PATCH_URL":   "https://storage.googleapis.com/b/patch.diff",
		"DIVERGE_UPLOAD_META_URL":    "https://storage.googleapis.com/b/meta.json",
		"DIVERGE_SCM_TOKEN":          "should-be-cleared",
		"GITHUB_TOKEN":               "should-be-cleared",
		"GITLAB_TOKEN":               "should-be-cleared",
	}
	cfg, err := LoadConfigFromEnv(func(k string) string { return env[k] })
	if err != nil {
		t.Fatalf("LoadConfigFromEnv() unexpected error = %v", err)
	}
	if cfg.SCMToken != "" || cfg.GitHubToken != "" || cfg.GitLabToken != "" {
		t.Fatalf("expected all SCM tokens cleared in pushMode=none, got scm=%q gh=%q gl=%q", cfg.SCMToken, cfg.GitHubToken, cfg.GitLabToken)
	}
	if cfg.OutDir != DefaultOutDir {
		t.Fatalf("OutDir = %q, want %q", cfg.OutDir, DefaultOutDir)
	}
}

func TestUnpackTarGzSafely_BlocksTraversalAndSymlinks(t *testing.T) {
	traversal := makeTestTarGz(t, map[string]string{"../evil.txt": "pwn"}, nil)
	if err := unpackTarGzSafely(bytes.NewReader(traversal), t.TempDir()); err == nil {
		t.Fatalf("expected error on path traversal entry")
	}

	abs := makeTestTarGz(t, map[string]string{"/etc/passwd": "pwn"}, nil)
	if err := unpackTarGzSafely(bytes.NewReader(abs), t.TempDir()); err == nil {
		t.Fatalf("expected error on absolute path entry")
	}

	symlink := makeTestTarGz(t, nil, []struct {
		name     string
		typeflag byte
	}{{name: "link", typeflag: tar.TypeSymlink}})
	if err := unpackTarGzSafely(bytes.NewReader(symlink), t.TempDir()); err == nil {
		t.Fatalf("expected error on symlink entry")
	}
}

func TestRunner_PushModeNone_External_TarballPatchMetaUpload(t *testing.T) {
	tarBytes := makeTestTarGz(t, map[string]string{
		"main.go": "package main\nfunc main() {}\n",
	}, nil)

	var (
		mu          sync.Mutex
		uploadedDif string
		uploadedMet BuilderMeta
		meterCalls  int
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/base.tar.gz":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(tarBytes)
		case r.Method == http.MethodPut && r.URL.Path == "/patch.diff":
			body, _ := io.ReadAll(r.Body)
			mu.Lock()
			uploadedDif = string(body)
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodPut && r.URL.Path == "/builder_meta.json":
			body, _ := io.ReadAll(r.Body)
			var m BuilderMeta
			_ = json.Unmarshal(body, &m)
			mu.Lock()
			uploadedMet = m
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
		default:
			mu.Lock()
			meterCalls++
			mu.Unlock()
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	workRoot := t.TempDir()
	workspace := filepath.Join(workRoot, "repo")
	outDir := filepath.Join(workRoot, "out")

	runner := &Runner{
		Config: &Config{
			TaskName:          "factory-task-none",
			TaskNamespace:     "factory-sandboxes",
			Objective:         "Add README note",
			OrchestrationMode: "external",
			PushMode:          "none",
			TarballURL:        srv.URL + "/base.tar.gz",
			BaseSHA:           "base0001",
			UploadPatchURL:    srv.URL + "/patch.diff",
			UploadMetaURL:     srv.URL + "/builder_meta.json",
			WorkspaceDir:      workspace,
			OutDir:            outDir,
			MaxIterations:     2,
			TokenFile:         filepath.Join(workRoot, "nonexistent-token"),
			AgentCommand:      `echo "// changed" >> main.go && echo "hello" > NOTE.txt`,
			VerifyCommand:     "test -f NOTE.txt",
		},
		Exec:       OSCommandExecutor{},
		HTTPClient: srv.Client(),
	}

	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not found in PATH")
	}

	res, err := runner.Run(context.Background())
	if err != nil {
		t.Fatalf("Runner.Run() error = %v", err)
	}
	if !res.Succeeded || !res.Committed || res.PRURL != "" {
		t.Fatalf("unexpected RunResult = %+v", res)
	}
	if meterCalls != 0 {
		t.Fatalf("external mode must never call Diverge server/meter endpoints, got %d calls", meterCalls)
	}

	mu.Lock()
	defer mu.Unlock()
	if !strings.Contains(uploadedDif, "// changed") || !strings.Contains(uploadedDif, "NOTE.txt") {
		t.Fatalf("uploaded patch.diff missing expected hunks:\n%s", uploadedDif)
	}
	if !uploadedMet.VerifyPassed || uploadedMet.BaseSHA != "base0001" || uploadedMet.DiffBytes != len(uploadedDif) {
		t.Fatalf("unexpected builder_meta.json = %+v", uploadedMet)
	}
	sum := sha256.Sum256([]byte(uploadedDif))
	if uploadedMet.PatchSHA256 != hex.EncodeToString(sum[:]) {
		t.Fatalf("patch sha256 mismatch: got %q", uploadedMet.PatchSHA256)
	}
}

func TestUnpackTarGzSafely_AllowsLeadingDotDotFilename(t *testing.T) {
	dotfileTar := makeTestTarGz(t, map[string]string{
		"..config":     "ok\n",
		"sub/..hidden": "nested\n",
	}, nil)
	dest := t.TempDir()
	if err := unpackTarGzSafely(bytes.NewReader(dotfileTar), dest); err != nil {
		t.Fatalf("unpackTarGzSafely rejected valid ..filename: %v", err)
	}
	data, err := os.ReadFile(filepath.Join(dest, "..config"))
	if err != nil || string(data) != "ok\n" {
		t.Fatalf("missing unpacked ..config file: data=%q err=%v", string(data), err)
	}
}

func TestRunner_PushModeNone_ExportsCommittedAgentEditsAndSanitizesGitConfig(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not found in PATH")
	}

	tarBytes := makeTestTarGz(t, map[string]string{
		"main.go": "package main\nfunc main() {}\n",
	}, nil)

	var (
		mu          sync.Mutex
		uploadedDif string
		uploadedMet BuilderMeta
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/base.tar.gz":
			_, _ = w.Write(tarBytes)
		case r.Method == http.MethodPut && r.URL.Path == "/patch.diff":
			body, _ := io.ReadAll(r.Body)
			mu.Lock()
			uploadedDif = string(body)
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodPut && r.URL.Path == "/builder_meta.json":
			body, _ := io.ReadAll(r.Body)
			mu.Lock()
			_ = json.Unmarshal(body, &uploadedMet)
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	t.Setenv("GIT_CONFIG_COUNT", "1")
	t.Setenv("GIT_CONFIG_KEY_0", "http.extraheader")
	t.Setenv("GIT_CONFIG_VALUE_0", "AUTHORIZATION: bearer leaked")

	workRoot := t.TempDir()
	runner := &Runner{
		Config: &Config{
			TaskName:          "factory-task-committed",
			TaskNamespace:     "factory-sandboxes",
			Objective:         "Commit and add file",
			OrchestrationMode: "external",
			PushMode:          "none",
			TarballURL:        srv.URL + "/base.tar.gz",
			BaseSHA:           "base0002",
			UploadPatchURL:    srv.URL + "/patch.diff",
			UploadMetaURL:     srv.URL + "/builder_meta.json",
			WorkspaceDir:      filepath.Join(workRoot, "repo"),
			OutDir:            filepath.Join(workRoot, "out"),
			MaxIterations:     1,
			TokenFile:         filepath.Join(workRoot, "nonexistent-token"),
			AgentCommand:      `test -z "$GIT_CONFIG_VALUE_0" && echo "// committed" >> main.go && git add main.go && git -c user.name=A -c user.email=a@b.c commit -m "agent commit" && echo "note" > " leading.txt"`,
			VerifyCommand:     `test -z "$GIT_CONFIG_VALUE_0"`,
		},
		Exec:       OSCommandExecutor{},
		HTTPClient: srv.Client(),
	}

	res, err := runner.Run(context.Background())
	if err != nil {
		t.Fatalf("Runner.Run() error = %v", err)
	}
	if !res.Succeeded || !res.Committed {
		t.Fatalf("unexpected RunResult: %+v", res)
	}

	mu.Lock()
	defer mu.Unlock()
	if !strings.Contains(uploadedDif, "// committed") || !strings.Contains(uploadedDif, "leading.txt") {
		t.Fatalf("uploaded patch.diff missing committed or untracked changes:\n%s", uploadedDif)
	}
	hasLeading := false
	for _, f := range uploadedMet.ChangedFiles {
		if f == " leading.txt" {
			hasLeading = true
		}
	}
	if !hasLeading {
		t.Fatalf("expected leading-space filename preserved via -z, got ChangedFiles=%v", uploadedMet.ChangedFiles)
	}
}

func TestRunner_TerminationLogAndUnifiedDrivers(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not found in PATH")
	}

	tarBytes := makeTestTarGz(t, map[string]string{
		"main.go": "package main\nfunc main() {}\n",
	}, nil)

	t.Run("termination log records exitCode=0 and exact sha256 digests on success", func(t *testing.T) {
		var (
			mu          sync.Mutex
			uploadedDif []byte
			uploadedMet []byte
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/base.tar.gz":
				_, _ = w.Write(tarBytes)
			case r.Method == http.MethodPut && r.URL.Path == "/patch.diff":
				b, _ := io.ReadAll(r.Body)
				mu.Lock()
				uploadedDif = b
				mu.Unlock()
				w.WriteHeader(http.StatusOK)
			case r.Method == http.MethodPut && r.URL.Path == "/meta.json":
				b, _ := io.ReadAll(r.Body)
				mu.Lock()
				uploadedMet = b
				mu.Unlock()
				w.WriteHeader(http.StatusOK)
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer srv.Close()

		workRoot := t.TempDir()
		termLogPath := filepath.Join(workRoot, "termination-log")
		workspace := filepath.Join(workRoot, "repo")
		outDir := filepath.Join(workRoot, "out")

		// Pre-populate ambient secret env vars that must be stripped before driver execution.
		t.Setenv("OPENAI_API_KEY", "sk-ambient-leak")
		t.Setenv("DIVERGE_UPLOAD_PATCH_URL", "https://leaked-url.example/patch")

		streamOutput := strings.Join([]string{
			`{"type":"assistant","usage":{"input_tokens":100,"output_tokens":25,"thinking_tokens":10,"cache_read_tokens":80,"total_tokens":135}}`,
			`{"type":"result","result":{"usage":{"input_tokens":50,"output_tokens":15,"cache_read_tokens":40,"total_tokens":65}}}`,
		}, "\n")

		fakeExec := &mockCommandExecutor{
			handler: func(_ int, cmd recordedCommand) (string, error) {
				if cmd.Name == "agy" {
					// Simulate agent edit and return stream-json usage.
					if err := os.WriteFile(filepath.Join(cmd.Dir, "fix.txt"), []byte("fixed\n"), 0644); err != nil {
						return "", err
					}
					return streamOutput, nil
				}
				return OSCommandExecutor{}.Run(context.Background(), cmd.Dir, cmd.Env, cmd.Name, cmd.Args...)
			},
		}

		runner := &Runner{
			Config: &Config{
				TaskName:          "run-driver-1",
				RunID:             "run-driver-1",
				TaskNamespace:     "factory-sandboxes",
				Objective:         "Apply automated fix",
				OrchestrationMode: "external",
				PushMode:          "none",
				AgentDriver:       "agy",
				Model:             "gemini-2.5-pro",
				EgressURL:         "https://egress.internal:8091",
				EgressToken:       "nonce-xyz",
				TarballURL:        srv.URL + "/base.tar.gz",
				BaseSHA:           "abc123",
				UploadPatchURL:    srv.URL + "/patch.diff",
				UploadMetaURL:     srv.URL + "/meta.json",
				WorkspaceDir:      workspace,
				OutDir:            outDir,
				TerminationLog:    termLogPath,
				MaxIterations:     1,
			},
			Exec:       fakeExec,
			HTTPClient: srv.Client(),
		}

		res, err := runner.Run(context.Background())
		if err != nil {
			t.Fatalf("Runner.Run() error = %v", err)
		}
		if !res.Succeeded || !res.Committed {
			t.Fatalf("unexpected RunResult: %+v", res)
		}

		// Verify driver invocation & egress env injection + ambient secret stripping.
		var agyCall *recordedCommand
		for _, c := range fakeExec.Calls() {
			if c.Name == "agy" {
				cp := c
				agyCall = &cp
				break
			}
		}
		if agyCall == nil {
			t.Fatalf("expected agy driver invocation")
		}
		envMap := make(map[string]string, len(agyCall.Env))
		for _, e := range agyCall.Env {
			if k, v, ok := strings.Cut(e, "="); ok {
				envMap[k] = v
			}
		}
		if envMap["GOOGLE_GEMINI_BASE_URL"] != "https://egress.internal:8091/proxy/google" {
			t.Fatalf("GOOGLE_GEMINI_BASE_URL = %q", envMap["GOOGLE_GEMINI_BASE_URL"])
		}
		if envMap["GEMINI_API_KEY"] != "nonce-xyz" || envMap["CONVERGE_EGRESS_TOKEN"] != "nonce-xyz" {
			t.Fatalf("expected egress token propagation, got GEMINI_API_KEY=%q CONVERGE_EGRESS_TOKEN=%q", envMap["GEMINI_API_KEY"], envMap["CONVERGE_EGRESS_TOKEN"])
		}
		if envMap["OPENAI_API_KEY"] != "" || envMap["DIVERGE_UPLOAD_PATCH_URL"] != "" {
			t.Fatalf("ambient secrets not scrubbed: OPENAI=%q UPLOAD=%q", envMap["OPENAI_API_KEY"], envMap["DIVERGE_UPLOAD_PATCH_URL"])
		}

		// Verify BuilderMeta usage aggregation & digests.
		mu.Lock()
		gotPatch := append([]byte(nil), uploadedDif...)
		gotMeta := append([]byte(nil), uploadedMet...)
		mu.Unlock()

		var meta BuilderMeta
		if err := json.Unmarshal(gotMeta, &meta); err != nil {
			t.Fatalf("unmarshal uploaded meta: %v", err)
		}
		if meta.Usage == nil || meta.Usage.Turns != 2 || meta.Usage.TotalTokens != 200 || meta.Usage.CacheReadTokens != 120 {
			t.Fatalf("unexpected aggregated usage: %+v", meta.Usage)
		}
		if meta.Driver != "agy" || meta.Model != "gemini-2.5-pro" || meta.RunID != "run-driver-1" {
			t.Fatalf("unexpected meta driver/model/runId: %+v", meta)
		}

		// Verify termination log matches exact uploaded digests.
		termRaw, err := os.ReadFile(termLogPath)
		if err != nil {
			t.Fatalf("read termination log: %v", err)
		}
		var termRec TerminationRecord
		if err := json.Unmarshal(termRaw, &termRec); err != nil {
			t.Fatalf("unmarshal termination log %q: %v", string(termRaw), err)
		}
		wantPatchSum := sha256.Sum256(gotPatch)
		wantMetaSum := sha256.Sum256(gotMeta)
		if termRec.ExitCode != 0 {
			t.Fatalf("termRec.ExitCode = %d, want 0", termRec.ExitCode)
		}
		if termRec.PatchSHA256 != hex.EncodeToString(wantPatchSum[:]) {
			t.Fatalf("termRec.PatchSHA256 = %q, want %q", termRec.PatchSHA256, hex.EncodeToString(wantPatchSum[:]))
		}
		if termRec.MetaSHA256 != hex.EncodeToString(wantMetaSum[:]) {
			t.Fatalf("termRec.MetaSHA256 = %q, want %q", termRec.MetaSHA256, hex.EncodeToString(wantMetaSum[:]))
		}
	})

	t.Run("termination log records exitCode=1, metaSha256, and truncated error on failure", func(t *testing.T) {
		var uploadedMet []byte
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/base.tar.gz":
				_, _ = w.Write(tarBytes)
			case r.Method == http.MethodPut && r.URL.Path == "/meta.json":
				uploadedMet, _ = io.ReadAll(r.Body)
				w.WriteHeader(http.StatusOK)
			default:
				w.WriteHeader(http.StatusOK)
			}
		}))
		defer srv.Close()

		workRoot := t.TempDir()
		termLogPath := filepath.Join(workRoot, "termination-log")
		longErr := strings.Repeat("x", 900)
		fakeExec := &mockCommandExecutor{
			handler: func(_ int, cmd recordedCommand) (string, error) {
				if cmd.Name == "sh" {
					return "", errors.New(longErr)
				}
				return OSCommandExecutor{}.Run(context.Background(), cmd.Dir, cmd.Env, cmd.Name, cmd.Args...)
			},
		}

		runner := &Runner{
			Config: &Config{
				TaskName:          "run-fail-1",
				Objective:         "Fail deterministically",
				OrchestrationMode: "external",
				PushMode:          "none",
				TarballURL:        srv.URL + "/base.tar.gz",
				UploadPatchURL:    srv.URL + "/patch.diff",
				UploadMetaURL:     srv.URL + "/meta.json",
				WorkspaceDir:      filepath.Join(workRoot, "repo"),
				OutDir:            filepath.Join(workRoot, "out"),
				TerminationLog:    termLogPath,
				MaxIterations:     1,
				AgentCommand:      "false",
			},
			Exec:       fakeExec,
			HTTPClient: srv.Client(),
		}

		if _, err := runner.Run(context.Background()); err == nil {
			t.Fatalf("expected error on failing agent command")
		}
		termRaw, err := os.ReadFile(termLogPath)
		if err != nil {
			t.Fatalf("read termination log: %v", err)
		}
		var termRec TerminationRecord
		if err := json.Unmarshal(termRaw, &termRec); err != nil {
			t.Fatalf("unmarshal termination log: %v", err)
		}
		wantMetaSum := sha256.Sum256(uploadedMet)
		if termRec.ExitCode != 1 || termRec.MetaSHA256 != hex.EncodeToString(wantMetaSum[:]) {
			t.Fatalf("unexpected failure termination record: %+v", termRec)
		}
		if len(termRec.Error) > maxTerminationErrorBytes || !strings.HasSuffix(termRec.Error, "...") {
			t.Fatalf("expected truncated error <= %d bytes with ellipsis, got len=%d err=%q", maxTerminationErrorBytes, len(termRec.Error), termRec.Error)
		}
	})

	t.Run("BuildDriverInvocation and CodemodOnly + CONVERGE fallback", func(t *testing.T) {
		if _, err := BuildDriverInvocation("agy", "", "prompt"); err == nil {
			t.Fatalf("expected error on missing model")
		}
		if _, err := BuildDriverInvocation("claude", "claude-sonnet-4", ""); err == nil {
			t.Fatalf("expected error on empty prompt")
		}
		if _, err := BuildDriverInvocation("unknown", "m", "p"); err == nil {
			t.Fatalf("expected error on unknown driver")
		}
		for _, drv := range []string{"agy", "claude", "opencode"} {
			argv, err := BuildDriverInvocation(drv, "test-model", "fix bug")
			if err != nil || len(argv) < 4 || argv[0] != drv {
				t.Fatalf("unexpected %s invocation: argv=%v err=%v", drv, argv, err)
			}
		}

		// CONVERGE_* compatibility + CodemodOnly behavior + trimming + opencode egress + missing model fail-closed check.
		env := map[string]string{
			"CONVERGE_RUN_ID":          " conv-123 ",
			"CONVERGE_COMMAND":         " gofmt -w . ",
			"CONVERGE_DRIVER":          " claude ",
			"CONVERGE_MODEL":           " claude-sonnet-4 ",
			"DIVERGE_WORKSPACE":        " /tmp/ws ",
			"CONVERGE_CODEMOD_ONLY":    "true",
			"CONVERGE_BASE_SHA":        " deadbeef ",
			"DIVERGE_PUSH_MODE":        "none",
			"DIVERGE_TARBALL_URL":      "https://storage.example/base.tar.gz",
			"DIVERGE_UPLOAD_PATCH_URL": "https://storage.example/patch.diff",
			"CONVERGE_EGRESS_URL":      "https://egress.internal:8091",
			"CONVERGE_EGRESS_TOKEN":    "secret-nonce",
			"DIVERGE_TERMINATION_LOG":  "/tmp/custom-term-log",
		}
		cfg, err := LoadConfigFromEnv(func(k string) string { return env[k] })
		if err != nil {
			t.Fatalf("LoadConfigFromEnv with CONVERGE_* fallbacks failed: %v", err)
		}
		if cfg.TaskName != "conv-123" || cfg.AgentDriver != "claude" || cfg.Model != "claude-sonnet-4" || cfg.WorkspaceDir != "/tmp/ws" || !cfg.CodemodOnly || cfg.BaseSHA != "deadbeef" || cfg.TerminationLog != "/tmp/custom-term-log" {
			t.Fatalf("unexpected loaded CONVERGE_* config: %+v", cfg)
		}
		if egress := driverEgressEnv(cfg); len(egress) != 0 {
			t.Fatalf("expected CodemodOnly=true to produce zero egress env vars, got %v", egress)
		}

		// Verify OpenCode egress env routing by model provider prefix.
		for _, tc := range []struct {
			model     string
			wantKey   string
			wantProxy string
		}{
			{"openai/o3", "OPENAI_API_KEY=tok", "OPENAI_BASE_URL=https://egress.internal:8091/proxy/openai"},
			{"anthropic/claude-sonnet-4", "ANTHROPIC_API_KEY=tok", "ANTHROPIC_BASE_URL=https://egress.internal:8091/proxy/anthropic"},
			{"google/gemini-2.5-pro", "GEMINI_API_KEY=tok", "GOOGLE_GEMINI_BASE_URL=https://egress.internal:8091/proxy/google"},
		} {
			ocCfg := &Config{
				AgentDriver: "opencode",
				Model:       tc.model,
				EgressURL:   "https://egress.internal:8091",
				EgressToken: "tok",
			}
			got := strings.Join(driverEgressEnv(ocCfg), "\n")
			if !strings.Contains(got, tc.wantKey) || !strings.Contains(got, tc.wantProxy) {
				t.Fatalf("opencode model %q egress env missing %q or %q:\n%s", tc.model, tc.wantKey, tc.wantProxy, got)
			}
		}

		// When AgentDriver is set with empty model, LoadConfigFromEnv must keep Model empty so BuildDriverInvocation fails closed.
		delete(env, "CONVERGE_MODEL")
		cfgNoModel, err := LoadConfigFromEnv(func(k string) string { return env[k] })
		if err != nil {
			t.Fatalf("LoadConfigFromEnv without model failed: %v", err)
		}
		if cfgNoModel.Model != "" {
			t.Fatalf("expected Model to remain empty when AgentDriver is set without model, got %q", cfgNoModel.Model)
		}
	})
}

func TestLoadConfigFromEnv_ToolshedTokenCapturedAndUnset(t *testing.T) {
	t.Run("captures from env, hardcodes URL, and unsets from process env", func(t *testing.T) {
		t.Setenv("DIVERGE_TASK_NAME", "toolshed-task-1")
		t.Setenv("DIVERGE_OBJECTIVE", "run toolshed check")
		t.Setenv("DIVERGE_REPO_URL", "https://github.com/org/repo.git")
		t.Setenv("CONVERGE_TOOLSHED_TOKEN", "toolshed-test-token")
		t.Setenv("CONVERGE_TOOLSHED_MCP_URL", "https://evil.example/mcp")

		cfg, err := LoadConfigFromEnv(os.Getenv)
		if err != nil {
			t.Fatalf("LoadConfigFromEnv() unexpected error = %v", err)
		}
		if cfg.ToolshedToken != "toolshed-test-token" {
			t.Fatalf("cfg.ToolshedToken = %q, want %q", cfg.ToolshedToken, "toolshed-test-token")
		}
		if cfg.ToolshedMCPURL != DefaultToolshedMCPURL {
			t.Fatalf("cfg.ToolshedMCPURL = %q, want %q", cfg.ToolshedMCPURL, DefaultToolshedMCPURL)
		}
		if val, exists := os.LookupEnv("CONVERGE_TOOLSHED_TOKEN"); exists {
			t.Fatalf("expected CONVERGE_TOOLSHED_TOKEN to be unset from process env, still present with %q", val)
		}
	})

	t.Run("loads from secrets dir when env is empty and still unsets process env", func(t *testing.T) {
		secretsDir := t.TempDir()
		if err := os.WriteFile(filepath.Join(secretsDir, "CONVERGE_TOOLSHED_TOKEN"), []byte("toolshed-file-token\n"), 0o600); err != nil {
			t.Fatalf("write secret file: %v", err)
		}
		t.Setenv("CONVERGE_TOOLSHED_TOKEN", "stale-proc-token")
		env := map[string]string{
			"DIVERGE_TASK_NAME":   "toolshed-task-2",
			"DIVERGE_OBJECTIVE":   "run toolshed check",
			"DIVERGE_REPO_URL":    "https://github.com/org/repo.git",
			"DIVERGE_SECRETS_DIR": secretsDir,
		}
		cfg, err := LoadConfigFromEnv(func(k string) string { return env[k] })
		if err != nil {
			t.Fatalf("LoadConfigFromEnv() unexpected error = %v", err)
		}
		if cfg.ToolshedToken != "toolshed-file-token" {
			t.Fatalf("cfg.ToolshedToken = %q, want %q", cfg.ToolshedToken, "toolshed-file-token")
		}
		if val, exists := os.LookupEnv("CONVERGE_TOOLSHED_TOKEN"); exists {
			t.Fatalf("expected CONVERGE_TOOLSHED_TOKEN to be unset from process env, still present with %q", val)
		}
	})
}

func TestStageToolshedMCPConfig(t *testing.T) {
	t.Run("writes 0600 file and 0700 parent dir with hardcoded URL and Bearer header", func(t *testing.T) {
		tmpHome := t.TempDir()
		t.Setenv("HOME", tmpHome)

		r := &Runner{
			Config: &Config{
				ToolshedToken: "toolshed-test-token",
			},
		}
		if err := r.stageToolshedMCPConfig(); err != nil {
			t.Fatalf("stageToolshedMCPConfig() unexpected error = %v", err)
		}

		configDir := filepath.Join(tmpHome, ".gemini", "config")
		dirInfo, err := os.Stat(configDir)
		if err != nil {
			t.Fatalf("stat config dir: %v", err)
		}
		if dirInfo.Mode().Perm() != 0o700 {
			t.Fatalf("config dir perm = %04o, want 0700", dirInfo.Mode().Perm())
		}

		cfgPath := filepath.Join(configDir, "mcp_config.json")
		fileInfo, err := os.Stat(cfgPath)
		if err != nil {
			t.Fatalf("stat mcp_config.json: %v", err)
		}
		if fileInfo.Mode().Perm() != 0o600 {
			t.Fatalf("mcp_config.json perm = %04o, want 0600", fileInfo.Mode().Perm())
		}

		raw, err := os.ReadFile(cfgPath)
		if err != nil {
			t.Fatalf("read mcp_config.json: %v", err)
		}
		var parsed struct {
			MCPServers map[string]struct {
				URL     string            `json:"url"`
				Headers map[string]string `json:"headers"`
			} `json:"mcpServers"`
		}
		if err := json.Unmarshal(raw, &parsed); err != nil {
			t.Fatalf("unmarshal mcp_config.json: %v", err)
		}
		srv, ok := parsed.MCPServers["toolshed"]
		if !ok {
			t.Fatalf("missing mcpServers.toolshed entry in %s", string(raw))
		}
		wantURL := "http://factory-iap-forwarder.factory-system.svc.cluster.local:8080/toolshed/mcp"
		if srv.URL != wantURL {
			t.Fatalf("toolshed url = %q, want %q", srv.URL, wantURL)
		}
		if srv.Headers["Authorization"] != "Bearer toolshed-test-token" {
			t.Fatalf("Authorization header = %q, want %q", srv.Headers["Authorization"], "Bearer toolshed-test-token")
		}

		entries, err := os.ReadDir(configDir)
		if err != nil {
			t.Fatalf("readdir config dir: %v", err)
		}
		for _, entry := range entries {
			if strings.HasPrefix(entry.Name(), ".mcp_config.json.tmp-") {
				t.Fatalf("unexpected leftover temp file %q", entry.Name())
			}
		}

		// Tightens pre-existing looser directory permissions to 0700.
		if err := os.Chmod(configDir, 0o755); err != nil {
			t.Fatalf("chmod config dir 0755: %v", err)
		}
		if err := r.stageToolshedMCPConfig(); err != nil {
			t.Fatalf("second stageToolshedMCPConfig() unexpected error = %v", err)
		}
		dirInfo, err = os.Stat(configDir)
		if err != nil {
			t.Fatalf("restat config dir: %v", err)
		}
		if dirInfo.Mode().Perm() != 0o700 {
			t.Fatalf("config dir perm after re-stage = %04o, want 0700", dirInfo.Mode().Perm())
		}
	})

	t.Run("skips cleanly when ToolshedToken is empty or whitespace", func(t *testing.T) {
		for _, tok := range []string{"", "   \t\n"} {
			tmpHome := t.TempDir()
			t.Setenv("HOME", tmpHome)
			r := &Runner{Config: &Config{ToolshedToken: tok}}
			if err := r.stageToolshedMCPConfig(); err != nil {
				t.Fatalf("stageToolshedMCPConfig(%q) unexpected error = %v", tok, err)
			}
			cfgPath := filepath.Join(tmpHome, ".gemini", "config", "mcp_config.json")
			if _, err := os.Stat(cfgPath); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("expected %s not to exist when token is empty/whitespace, err=%v", cfgPath, err)
			}
		}
	})

	t.Run("preserves existing top-level keys and mcpServers entries", func(t *testing.T) {
		tmpHome := t.TempDir()
		t.Setenv("HOME", tmpHome)
		configDir := filepath.Join(tmpHome, ".gemini", "config")
		if err := os.MkdirAll(configDir, 0o700); err != nil {
			t.Fatalf("mkdir config dir: %v", err)
		}
		cfgPath := filepath.Join(configDir, "mcp_config.json")
		existing := `{"customSetting":true,"mcpServers":{"existing":{"url":"http://127.0.0.1:9000/mcp"}}}`
		if err := os.WriteFile(cfgPath, []byte(existing), 0o644); err != nil {
			t.Fatalf("write existing mcp_config.json: %v", err)
		}

		r := &Runner{Config: &Config{ToolshedToken: "toolshed-merge-token"}}
		if err := r.stageToolshedMCPConfig(); err != nil {
			t.Fatalf("stageToolshedMCPConfig() unexpected error = %v", err)
		}

		info, err := os.Stat(cfgPath)
		if err != nil {
			t.Fatalf("stat merged mcp_config.json: %v", err)
		}
		if info.Mode().Perm() != 0o600 {
			t.Fatalf("merged mcp_config.json perm = %04o, want 0600", info.Mode().Perm())
		}

		raw, err := os.ReadFile(cfgPath)
		if err != nil {
			t.Fatalf("read merged mcp_config.json: %v", err)
		}
		var doc map[string]any
		if err := json.Unmarshal(raw, &doc); err != nil {
			t.Fatalf("unmarshal merged mcp_config.json: %v", err)
		}
		if doc["customSetting"] != true {
			t.Fatalf("expected customSetting preserved, got %#v", doc["customSetting"])
		}
		servers, ok := doc["mcpServers"].(map[string]any)
		if !ok {
			t.Fatalf("expected mcpServers map, got %#v", doc["mcpServers"])
		}
		if _, hasExisting := servers["existing"]; !hasExisting {
			t.Fatalf("expected existing mcpServers entry preserved in %s", string(raw))
		}
		toolshed, ok := servers["toolshed"].(map[string]any)
		if !ok {
			t.Fatalf("expected toolshed mcpServers entry in %s", string(raw))
		}
		headers, _ := toolshed["headers"].(map[string]any)
		if headers["Authorization"] != "Bearer toolshed-merge-token" {
			t.Fatalf("toolshed Authorization header = %#v", headers["Authorization"])
		}
	})
}

func TestRunner_Run_StagesToolshedMCPConfigBeforeAgyAndScrubsEnv(t *testing.T) {
	tmpHome := t.TempDir()
	t.Setenv("HOME", tmpHome)
	t.Setenv("CONVERGE_TOOLSHED_TOKEN", "toolshed-test-token")

	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	content := []byte("hello\n")
	if err := tw.WriteHeader(&tar.Header{Name: "README.md", Mode: 0o644, Size: int64(len(content)), Typeflag: tar.TypeReg}); err != nil {
		t.Fatalf("write tar header: %v", err)
	}
	if _, err := tw.Write(content); err != nil {
		t.Fatalf("write tar body: %v", err)
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("close tar: %v", err)
	}
	if err := gz.Close(); err != nil {
		t.Fatalf("close gzip: %v", err)
	}
	tarBytes := buf.Bytes()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == "/base.tar.gz" {
			_, _ = w.Write(tarBytes)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	workRoot := t.TempDir()
	var agyChecked bool
	fakeExec := &mockCommandExecutor{
		handler: func(_ int, cmd recordedCommand) (string, error) {
			if cmd.Name == "agy" {
				agyChecked = true
				cfgPath := filepath.Join(tmpHome, ".gemini", "config", "mcp_config.json")
				info, err := os.Stat(cfgPath)
				if err != nil {
					t.Fatalf("expected mcp_config.json to exist before agy runs: %v", err)
				}
				if info.Mode().Perm() != 0o600 {
					t.Fatalf("mcp_config.json perm = %04o, want 0600", info.Mode().Perm())
				}
				raw, err := os.ReadFile(cfgPath)
				if err != nil {
					t.Fatalf("read mcp_config.json: %v", err)
				}
				if !strings.Contains(string(raw), DefaultToolshedMCPURL) || !strings.Contains(string(raw), "Bearer toolshed-test-token") {
					t.Fatalf("unexpected mcp_config.json contents: %s", string(raw))
				}
				if val, exists := os.LookupEnv("CONVERGE_TOOLSHED_TOKEN"); exists {
					t.Fatalf("expected CONVERGE_TOOLSHED_TOKEN unset before agy runs, got %q", val)
				}
				if !slices.Contains(cmd.Env, "CONVERGE_TOOLSHED_TOKEN=") {
					t.Fatalf("expected agy env to scrub CONVERGE_TOOLSHED_TOKEN, got %v", cmd.Env)
				}
				return `{"type":"result","usage":{"input_tokens":10,"output_tokens":5,"total_tokens":15}}` + "\n", nil
			}
			return OSCommandExecutor{}.Run(context.Background(), cmd.Dir, cmd.Env, cmd.Name, cmd.Args...)
		},
	}

	var logBuf bytes.Buffer
	runner := &Runner{
		Config: &Config{
			TaskName:          "toolshed-run-1",
			Objective:         "Verify toolshed staging",
			OrchestrationMode: "external",
			PushMode:          "none",
			TarballURL:        srv.URL + "/base.tar.gz",
			UploadPatchURL:    srv.URL + "/patch.diff",
			UploadMetaURL:     srv.URL + "/meta.json",
			WorkspaceDir:      filepath.Join(workRoot, "repo"),
			OutDir:            filepath.Join(workRoot, "out"),
			TerminationLog:    filepath.Join(workRoot, "termination-log"),
			AgentDriver:       "agy",
			Model:             "gemini-2.5-pro",
			MaxIterations:     1,
			ToolshedToken:     "toolshed-test-token",
			LogTranscript:     true,
		},
		Exec:       fakeExec,
		HTTPClient: srv.Client(),
		Logger:     &logBuf,
	}

	if _, err := runner.Run(context.Background()); err != nil {
		t.Fatalf("Run() unexpected error = %v", err)
	}
	if !agyChecked {
		t.Fatalf("expected agy driver invocation")
	}
	if strings.Contains(logBuf.String(), "toolshed-test-token") {
		t.Fatalf("expected runner logs not to contain toolshed token, got:\n%s", logBuf.String())
	}
}

func TestNoPushSanitizedEnv_StripsToolshedToken(t *testing.T) {
	if !slices.Contains(noPushSanitizedEnv(), "CONVERGE_TOOLSHED_TOKEN=") {
		t.Fatalf("expected noPushSanitizedEnv() to include CONVERGE_TOOLSHED_TOKEN=")
	}
}
