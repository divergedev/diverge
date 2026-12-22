//go:build unix

package agentrunner

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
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
	tickFile := filepath.Join(t.TempDir(), "ticks.log")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	done := make(chan error, 1)
	go func() {
		script := "sh -c 'trap \"\" TERM; while :; do echo tick >> " + tickFile + "; sleep 0.02; done' & wait"
		_, err := OSCommandExecutor{}.Run(ctx, "", nil, "sh", "-c", script)
		done <- err
	}()

	require.Eventually(t, func() bool {
		info, err := os.Stat(tickFile)
		return err == nil && info.Size() > 0
	}, 3*time.Second, 20*time.Millisecond)

	cancel()
	select {
	case err := <-done:
		require.Error(t, err)
	case <-time.After(10 * time.Second):
		t.Fatal("command did not exit after cancel")
	}

	// Verify the SIGTERM-ignoring descendant can no longer execute even if an init
	// process has not reaped a stopped zombie yet.
	infoAfter, err := os.Stat(tickFile)
	require.NoError(t, err)
	sizeAfter := infoAfter.Size()
	time.Sleep(150 * time.Millisecond)
	infoLater, err := os.Stat(tickFile)
	require.NoError(t, err)
	assert.Equal(t, sizeAfter, infoLater.Size(), "SIGTERM-ignoring descendant continued executing after Run returned")
}
