//go:build unix

package agentrunner

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestConfigureCommandProcessGroup(t *testing.T) {
	configureCommandProcessGroup(nil)

	cmd := exec.Command("sh", "-c", "sleep 10")
	configureCommandProcessGroup(cmd)
	require.NotNil(t, cmd.SysProcAttr)
	assert.True(t, cmd.SysProcAttr.Setpgid)
	assert.NotNil(t, cmd.Cancel)
	assert.Equal(t, 5*time.Second, cmd.WaitDelay)
	assert.NoError(t, cmd.Cancel())
}

func TestOSCommandExecutor_KillsSigtermIgnoringDescendantsOnCancel(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "child.pid")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	done := make(chan error, 1)
	go func() {
		_, err := OSCommandExecutor{}.Run(ctx, "", nil, "sh", "-c", "sh -c 'trap \"\" TERM; sleep 60' & echo $! > "+pidFile+"; wait")
		done <- err
	}()

	var childPID int
	require.Eventually(t, func() bool {
		b, err := os.ReadFile(pidFile)
		if err != nil {
			return false
		}
		pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
		if err != nil || pid <= 0 {
			return false
		}
		childPID = pid
		return true
	}, 3*time.Second, 20*time.Millisecond)

	cancel()
	select {
	case err := <-done:
		require.Error(t, err)
	case <-time.After(10 * time.Second):
		t.Fatal("command did not exit after cancel")
	}

	assert.ErrorIs(t, syscall.Kill(childPID, 0), syscall.ESRCH, "SIGTERM-ignoring descendant must be stopped before Run returns")
}
