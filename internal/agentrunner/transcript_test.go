package agentrunner

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func clearTranscriptTestEnv(t *testing.T) {
	t.Helper()
	for _, key := range []string{
		"DIVERGE_MACAROON_TOKEN",
		"ANTHROPIC_API_KEY",
		"OPENAI_API_KEY",
		"GEMINI_API_KEY",
		"GOOGLE_API_KEY",
		"GOOGLE_GENERATIVE_AI_API_KEY",
	} {
		t.Setenv(key, "")
	}
}

func TestLogTranscript(t *testing.T) {
	clearTranscriptTestEnv(t)

	const signedURL = "https://bucket/object?expires=1&sig=x"
	tokenFile := filepath.Join(t.TempDir(), "token")
	require.NoError(t, os.WriteFile(tokenFile, []byte("task-token\n"), 0o600))

	for _, tc := range []struct {
		name         string
		enabled      bool
		repoURL      string
		extraSecrets []string
		out          string
		want         string
	}{
		{"off by default", false, "", nil, `{"event":"init"}`, ""},
		{"one entry per event", true, "", nil, "{\"event\":\"init\"}\n\n{\"event\":\"tool\"}\n", "{\"event\":\"init\"}\n{\"event\":\"tool\"}\n"},
		{"tokens", true, "", nil, "task-token egress-token toolshed-token scm-token github-token gitlab-token", "[REDACTED] [REDACTED] [REDACTED] [REDACTED] [REDACTED] [REDACTED]\n"},
		{"signed URL", true, "", nil, signedURL, "[REDACTED]\n"},
		{"signed URL escaped by a JSON encoder", true, "", nil, `{"text":"https://bucket/object?expires=1\u0026sig=x"}`, "{\"text\":\"[REDACTED]\"}\n"},
		{"signed URL double-escaped in nested stream-json", true, "", nil, `{"tool_result":"{\"url\":\"https://bucket/object?expires=1\\u0026sig=x\"}"}`, `{"tool_result":"{\"url\":\"[REDACTED]\"}"}` + "\n"},
		{"repo URL embedded password", true, "https://user:repo-pass-test@github.com/org/repo.git", nil, "clone https://user:repo-pass-test@github.com/org/repo.git", "clone https://user:[REDACTED]@github.com/org/repo.git\n"},
		{"repo URL token username without password", true, "https://repo-user-token-test@github.com/org/repo.git", nil, "auth https://repo-user-token-test@github.com/org/repo.git", "auth https://[REDACTED]@github.com/org/repo.git\n"},
		{"repo URL standard username not redacted", true, "https://x-access-token@github.com/org/repo.git", nil, "auth x-access-token", "auth x-access-token\n"},
		{"pre-rotation token from extraSecrets", true, "", []string{"old-task-token"}, "old-task-token and task-token", "[REDACTED] and [REDACTED]\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			r := &Runner{Logger: &buf, Config: &Config{
				LogTranscript:  tc.enabled,
				RepoURL:        tc.repoURL,
				TokenFile:      tokenFile,
				EgressToken:    "egress-token",
				ToolshedToken:  "toolshed-token",
				SCMToken:       "scm-token",
				GitHubToken:    "github-token",
				GitLabToken:    "gitlab-token",
				UploadPatchURL: signedURL,
			}}
			r.logTranscript(tc.out, tc.extraSecrets...)
			require.Equal(t, tc.want, buf.String())
		})
	}

	t.Run("nil receiver and nil config do not panic", func(t *testing.T) {
		var nilRunner *Runner
		nilRunner.logTranscript("hello")
		(&Runner{}).logTranscript("hello")
	})
}

func TestLogTranscript_RedactsAmbientLLMKeys(t *testing.T) {
	clearTranscriptTestEnv(t)

	keys := map[string]string{
		"ANTHROPIC_API_KEY":            "fake-anthropic-key-value",
		"OPENAI_API_KEY":               "fake-openai-key-value",
		"GEMINI_API_KEY":               "fake-gemini-key-value",
		"GOOGLE_API_KEY":               "fake-google-key-value",
		"GOOGLE_GENERATIVE_AI_API_KEY": "fake-google-genai-key-value",
	}
	for k, v := range keys {
		t.Setenv(k, v)
	}

	var buf bytes.Buffer
	r := &Runner{Logger: &buf, Config: &Config{LogTranscript: true}}
	r.logTranscript("fake-anthropic-key-value fake-openai-key-value fake-gemini-key-value fake-google-key-value fake-google-genai-key-value")
	require.Equal(t, "[REDACTED] [REDACTED] [REDACTED] [REDACTED] [REDACTED]\n", buf.String())
}

func TestLoadConfigFromEnv_LogTranscript(t *testing.T) {
	for _, tc := range []struct {
		raw  string
		want bool
	}{
		{"", false},
		{"false", false},
		{"1", false},
		{"true", true},
		{" TRUE ", true},
	} {
		t.Run("value_"+tc.raw, func(t *testing.T) {
			env := map[string]string{
				"DIVERGE_TASK_NAME":      "task-1",
				"DIVERGE_OBJECTIVE":      "fix bug",
				"DIVERGE_REPO_URL":       "https://github.com/org/repo.git",
				"DIVERGE_LOG_TRANSCRIPT": tc.raw,
			}
			cfg, err := LoadConfigFromEnv(func(k string) string { return env[k] })
			require.NoError(t, err)
			require.Equal(t, tc.want, cfg.LogTranscript)
		})
	}
}

type transcriptTestExecutor struct {
	run func(ctx context.Context, dir string, env []string, name string, args ...string) (string, error)
}

func (e transcriptTestExecutor) Run(ctx context.Context, dir string, env []string, name string, args ...string) (string, error) {
	return e.run(ctx, dir, env, name, args...)
}

func TestRun_LogTranscript(t *testing.T) {
	clearTranscriptTestEnv(t)

	const egressSecret = "egress-secret-test"
	driverOut := "{\"event\":\"init\",\"tok\":\"" + egressSecret + "\"}\n{\"event\":\"done\"}\n"

	newRunner := func(exec CommandExecutor, logBuf *bytes.Buffer) *Runner {
		return &Runner{
			Exec:   exec,
			Logger: logBuf,
			Config: &Config{
				TaskName:          "task-transcript",
				Objective:         "verify logging",
				RepoURL:           "https://github.com/org/repo.git",
				BaseBranch:        "main",
				WorkingBranch:     "agent/task-transcript",
				OrchestrationMode: "external",
				PushMode:          "git",
				WorkspaceDir:      t.TempDir(),
				TerminationLog:    filepath.Join(t.TempDir(), "termination-log"),
				AgentDriver:       "claude",
				Model:             "claude-sonnet-4",
				MaxIterations:     1,
				EgressToken:       egressSecret,
				LogTranscript:     true,
			},
		}
	}

	t.Run("success logs redacted lines", func(t *testing.T) {
		var buf bytes.Buffer
		exec := transcriptTestExecutor{run: func(_ context.Context, _ string, _ []string, name string, _ ...string) (string, error) {
			if name == "claude" {
				return driverOut, nil
			}
			return "", nil
		}}
		res, err := newRunner(exec, &buf).Run(context.Background())
		require.NoError(t, err)
		require.True(t, res.Succeeded)
		require.Contains(t, buf.String(), `{"event":"init","tok":"[REDACTED]"}`)
		require.Contains(t, buf.String(), `{"event":"done"}`)
		require.NotContains(t, buf.String(), egressSecret)
	})

	t.Run("non-interrupt failure does not double-log transcript", func(t *testing.T) {
		var buf bytes.Buffer
		exec := transcriptTestExecutor{run: func(_ context.Context, _ string, _ []string, name string, _ ...string) (string, error) {
			if name == "claude" {
				return driverOut, errors.New("driver exit 1")
			}
			return "", nil
		}}
		_, err := newRunner(exec, &buf).Run(context.Background())
		require.Error(t, err)
		require.NotContains(t, buf.String(), `{"event":"init"`)
		require.NotContains(t, buf.String(), `{"event":"done"}`)
	})

	t.Run("interrupted logs redacted partial transcript", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		var buf bytes.Buffer
		exec := transcriptTestExecutor{run: func(_ context.Context, _ string, _ []string, name string, _ ...string) (string, error) {
			if name == "claude" {
				cancel()
				return driverOut, context.Canceled
			}
			return "", nil
		}}
		_, err := newRunner(exec, &buf).Run(ctx)
		require.ErrorIs(t, err, ErrInterrupted)
		require.Contains(t, buf.String(), `{"event":"init","tok":"[REDACTED]"}`)
		require.Contains(t, buf.String(), `{"event":"done"}`)
		require.NotContains(t, buf.String(), egressSecret)
	})
}

func TestRun_RedactsToolshedTokenInErrors(t *testing.T) {
	clearTranscriptTestEnv(t)
	const secret = "toolshed-leak-test-token"

	var tarBuf bytes.Buffer
	gz := gzip.NewWriter(&tarBuf)
	tw := tar.NewWriter(gz)
	content := []byte("hello\n")
	require.NoError(t, tw.WriteHeader(&tar.Header{Name: "README.md", Mode: 0o644, Size: int64(len(content)), Typeflag: tar.TypeReg}))
	_, err := tw.Write(content)
	require.NoError(t, err)
	require.NoError(t, tw.Close())
	require.NoError(t, gz.Close())
	tarBytes := tarBuf.Bytes()

	for _, tc := range []struct {
		name   string
		driver string
		cmd    string
	}{
		{name: "driver failure", driver: "claude", cmd: ""},
		{name: "agent command failure", driver: "", cmd: "cat mcp_config.json; exit 1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			var uploadedMeta []byte
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == http.MethodGet && r.URL.Path == "/base.tar.gz":
					_, _ = w.Write(tarBytes)
				case r.Method == http.MethodPut && r.URL.Path == "/meta":
					uploadedMeta, _ = io.ReadAll(r.Body)
					w.WriteHeader(http.StatusOK)
				default:
					w.WriteHeader(http.StatusOK)
				}
			}))
			defer srv.Close()

			termPath := filepath.Join(t.TempDir(), "termination-log")
			outDir := t.TempDir()
			wsDir := t.TempDir()
			exec := transcriptTestExecutor{run: func(_ context.Context, _ string, _ []string, name string, _ ...string) (string, error) {
				if name == "claude" || name == "sh" {
					msg := "Authorization: Bearer " + secret
					return msg, errors.New("exit status 1 (output: " + msg + ")")
				}
				return "", nil
			}}
			var logBuf bytes.Buffer
			r := &Runner{
				Exec:   exec,
				Logger: &logBuf,
				Config: &Config{
					TaskName:          "task-redact-err",
					Objective:         "redact token in errors",
					RepoURL:           "https://github.com/org/repo.git",
					BaseBranch:        "main",
					WorkingBranch:     "agent/task-redact-err",
					OrchestrationMode: "external",
					PushMode:          "none",
					TarballURL:        srv.URL + "/base.tar.gz",
					UploadMetaURL:     srv.URL + "/meta",
					WorkspaceDir:      wsDir,
					OutDir:            outDir,
					TerminationLog:    termPath,
					AgentDriver:       tc.driver,
					AgentCommand:      tc.cmd,
					Model:             "claude-sonnet-4",
					MaxIterations:     1,
					ToolshedToken:     secret,
				},
			}
			_, err := r.Run(context.Background())
			require.Error(t, err)
			require.NotContains(t, err.Error(), secret)
			require.Contains(t, err.Error(), "[REDACTED]")

			termBytes, readErr := os.ReadFile(termPath)
			require.NoError(t, readErr)
			require.NotContains(t, string(termBytes), secret)
			require.Contains(t, string(termBytes), "[REDACTED]")

			if len(uploadedMeta) > 0 {
				require.NotContains(t, string(uploadedMeta), secret)
			}
			metaBytes, readErr := os.ReadFile(filepath.Join(outDir, "builder_meta.json"))
			if readErr == nil {
				require.NotContains(t, string(metaBytes), secret)
			}
		})
	}
}
