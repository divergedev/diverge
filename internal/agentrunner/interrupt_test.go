package agentrunner

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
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
	"time"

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

	// Ensure DIVERGE_UPLOAD_CHECKPOINT_URL is scrubbed from child environments.
	assert.Contains(t, noPushSanitizedEnv(), "DIVERGE_UPLOAD_CHECKPOINT_URL=")

	// End-to-end Run cancellation test: cancel ctx while AgentCommand runs and assert ErrInterrupted + termination log.
	runTermLog := filepath.Join(t.TempDir(), "run-termination.json")
	runWS := t.TempDir()
	var tarBuf bytes.Buffer
	gw := gzip.NewWriter(&tarBuf)
	tw := tar.NewWriter(gw)
	mainContent := []byte("package main\n")
	require.NoError(t, tw.WriteHeader(&tar.Header{Name: "main.go", Mode: 0o644, Size: int64(len(mainContent))}))
	_, err = tw.Write(mainContent)
	require.NoError(t, err)
	require.NoError(t, tw.Close())
	require.NoError(t, gw.Close())
	baseTarGz := tarBuf.Bytes()

	var runGotPatch []byte
	runSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/base.tar.gz" && r.Method == http.MethodGet:
			w.Header().Set("Content-Type", "application/gzip")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(baseTarGz)
		case r.URL.Path == "/wip.patch" && r.Method == http.MethodPut:
			b, _ := io.ReadAll(r.Body)
			runGotPatch = b
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer runSrv.Close()

	marker := filepath.Join(runWS, "started.flag")
	runRunner := NewRunner(&Config{
		TaskName:            "task-run-cancel",
		Objective:           "edit then wait for SIGTERM",
		OrchestrationMode:   "external",
		PushMode:            "none",
		WorkspaceDir:        runWS,
		TarballURL:          runSrv.URL + "/base.tar.gz",
		UploadPatchURL:      runSrv.URL + "/patch.diff",
		UploadCheckpointURL: runSrv.URL + "/wip.patch",
		TerminationLog:      runTermLog,
		MaxIterations:       1,
		AgentCommand:        "echo '// run-wip' > run_wip.txt && touch " + marker + " && sleep 30",
	})
	runRunner.HTTPClient = runSrv.Client()
	runCtx, runCancel := context.WithCancel(context.Background())
	defer runCancel()

	errCh := make(chan error, 1)
	resCh := make(chan *RunResult, 1)
	go func() {
		rr, rErr := runRunner.Run(runCtx)
		resCh <- rr
		errCh <- rErr
	}()

	require.Eventually(t, func() bool {
		_, statErr := os.Stat(marker)
		return statErr == nil
	}, 5*time.Second, 20*time.Millisecond)
	runCancel()

	runErr := <-errCh
	runRes := <-resCh
	assert.ErrorIs(t, runErr, ErrInterrupted)
	require.NotNil(t, runRes)
	assert.True(t, runRes.Interrupted)
	require.NotEmpty(t, runGotPatch)
	runSum := sha256.Sum256(runGotPatch)
	runWantSHA := hex.EncodeToString(runSum[:])
	assert.Equal(t, runWantSHA, runRes.CheckpointSHA256)

	runRawTerm, readErr := os.ReadFile(runTermLog)
	require.NoError(t, readErr)
	var runRec TerminationRecord
	require.NoError(t, json.Unmarshal(runRawTerm, &runRec))
	assert.Equal(t, 143, runRec.ExitCode)
	assert.True(t, runRec.Interrupted)
	assert.Equal(t, runWantSHA, runRec.CheckpointSHA256)
}

func TestHandleInterrupt_OversizedDiffAbortsBoundedWithoutUpload(t *testing.T) {
	ws := t.TempDir()
	require.NoError(t, exec.Command("git", "init", ws).Run())
	require.NoError(t, exec.Command("git", "-C", ws, "config", "user.email", "test@example.com").Run())
	require.NoError(t, exec.Command("git", "-C", ws, "config", "user.name", "Test").Run())
	require.NoError(t, os.WriteFile(filepath.Join(ws, "main.go"), []byte("package main\n"), 0644))
	require.NoError(t, exec.Command("git", "-C", ws, "add", ".").Run())
	require.NoError(t, exec.Command("git", "-C", ws, "commit", "-m", "init").Run())

	// Create a >10 MiB untracked text file so git diff --binary exceeds maxCheckpointPatchBytes.
	big := bytes.Repeat([]byte("a"), maxCheckpointPatchBytes+1024)
	require.NoError(t, os.WriteFile(filepath.Join(ws, "big.txt"), big, 0644))

	uploaded := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/wip.patch" && r.Method == http.MethodPut {
			uploaded = true
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	termLog := filepath.Join(t.TempDir(), "term.json")
	outDir := t.TempDir()
	r := NewRunner(&Config{
		TaskName:            "task-oversized",
		Objective:           "cap diff",
		OrchestrationMode:   "external",
		PushMode:            "none",
		WorkspaceDir:        ws,
		OutDir:              outDir,
		UploadCheckpointURL: srv.URL + "/wip.patch",
		TerminationLog:      termLog,
	})
	r.HTTPClient = srv.Client()

	res, err := r.handleInterrupt(OSCommandExecutor{}, 1)
	assert.ErrorIs(t, err, ErrInterrupted)
	require.NotNil(t, res)
	assert.True(t, res.Interrupted)
	assert.Empty(t, res.CheckpointSHA256)
	assert.False(t, uploaded, "oversized checkpoint must not be uploaded")

	_, statErr := os.Stat(filepath.Join(outDir, "wip.patch"))
	assert.ErrorIs(t, statErr, os.ErrNotExist)

	rawTerm, readErr := os.ReadFile(termLog)
	require.NoError(t, readErr)
	var rec TerminationRecord
	require.NoError(t, json.Unmarshal(rawTerm, &rec))
	assert.Equal(t, 143, rec.ExitCode)
	assert.True(t, rec.Interrupted)
	assert.Empty(t, rec.CheckpointSHA256)
	assert.Contains(t, rec.Error, "exceeds")
}
