//go:build unix

package agentrunner

import (
	"os/exec"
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
