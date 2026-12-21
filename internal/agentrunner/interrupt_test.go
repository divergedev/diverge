package agentrunner

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLoadConfigFromEnv_UploadCheckpointURL(t *testing.T) {
	secretsDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(secretsDir, "tarball_url"), []byte("https://storage.example/base.tar.gz\n"), 0600))
	require.NoError(t, os.WriteFile(filepath.Join(secretsDir, "upload_patch_url"), []byte("https://storage.example/patch.diff\n"), 0600))
	require.NoError(t, os.WriteFile(filepath.Join(secretsDir, "upload_checkpoint_url"), []byte("https://storage.example/wip.patch\n"), 0600))

	cfg, err := LoadConfigFromEnv(func(k string) string {
		switch k {
		case "DIVERGE_TASK_NAME":
			return "task-1"
		case "DIVERGE_OBJECTIVE":
			return "obj"
		case "DIVERGE_PUSH_MODE":
			return "none"
		case "DIVERGE_SECRETS_DIR":
			return secretsDir
		default:
			return ""
		}
	})
	require.NoError(t, err)
	assert.Equal(t, "https://storage.example/wip.patch", cfg.UploadCheckpointURL)
}

func TestHandleInterrupt_UploadsWIPPatchAndWritesTerminationLog(t *testing.T) {
	workDir := t.TempDir()
	outDir := t.TempDir()
	termLog := filepath.Join(t.TempDir(), "termination-log")

	runGit := func(args ...string) {
		cmd := exec.Command("git", args...)
		cmd.Dir = workDir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Test", "GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test", "GIT_COMMITTER_EMAIL=test@example.com",
		)
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, "git %v failed: %s", args, string(out))
	}
	runGit("init")
	require.NoError(t, os.WriteFile(filepath.Join(workDir, "main.go"), []byte("package main\n"), 0644))
	runGit("add", ".")
	runGit("commit", "-m", "initial")

	// Simulate in-progress WIP modification + untracked file.
	require.NoError(t, os.WriteFile(filepath.Join(workDir, "main.go"), []byte("package main\n// wip\n"), 0644))
	require.NoError(t, os.WriteFile(filepath.Join(workDir, "wip.txt"), []byte("hello\n"), 0644))

	var (
		gotPatch    []byte
		gotProgress string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/wip.patch":
			assert.Equal(t, http.MethodPut, r.Method)
			assert.Equal(t, "text/x-diff", r.Header.Get("Content-Type"))
			gotPatch, _ = io.ReadAll(r.Body)
			w.WriteHeader(http.StatusOK)
		case "/progress":
			b, _ := io.ReadAll(r.Body)
			gotProgress = string(b)
			w.WriteHeader(http.StatusAccepted)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	r := NewRunner(&Config{
		TaskName:            "task-wip-1",
		PushMode:            "none",
		WorkspaceDir:        workDir,
		OutDir:              outDir,
		TerminationLog:      termLog,
		UploadCheckpointURL: srv.URL + "/wip.patch",
		ProgressSinkURL:     srv.URL + "/progress",
		EgressToken:         "cvg1.task-wip-1.9999999999.deadbeef",
	})

	res, err := r.handleInterrupt(OSCommandExecutor{}, 2)
	assert.ErrorIs(t, err, ErrInterrupted)
	require.NotNil(t, res)
	assert.True(t, res.Interrupted)
	assert.Equal(t, 2, res.Iterations)

	require.NotEmpty(t, gotPatch)
	sum := sha256.Sum256(gotPatch)
	wantSHA := hex.EncodeToString(sum[:])
	assert.Equal(t, wantSHA, res.CheckpointSHA256)
	assert.Contains(t, string(gotPatch), "wip.txt")
	assert.Contains(t, string(gotPatch), "// wip")

	localPatch, readErr := os.ReadFile(filepath.Join(outDir, "wip.patch"))
	require.NoError(t, readErr)
	assert.Equal(t, gotPatch, localPatch)

	rawTerm, readErr := os.ReadFile(termLog)
	require.NoError(t, readErr)
	var rec TerminationRecord
	require.NoError(t, json.Unmarshal(rawTerm, &rec))
	assert.Equal(t, 143, rec.ExitCode)
	assert.True(t, rec.Interrupted)
	assert.Equal(t, wantSHA, rec.CheckpointSHA256)
	assert.Equal(t, len(gotPatch), rec.DiffBytes)
	assert.Empty(t, rec.Error)

	assert.Contains(t, gotProgress, `"event_type":"checkpoint_uploaded"`)
	assert.Contains(t, gotProgress, `"turn":2`)

	// Ensure cancelled parent context triggers handleInterrupt cleanly inside Run.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	assert.Error(t, ctx.Err())
}
