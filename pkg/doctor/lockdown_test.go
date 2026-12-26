package doctor

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestEvaluateLockdownProfile_Matrix(t *testing.T) {
	_, err := EvaluateLockdownProfile("invalid", ClusterPosture{})
	assert.True(t, errors.Is(err, ErrUnknownLockdownProfile))

	full := ClusterPosture{
		NetworkPolicyEgressDeny: true,
		NonRootPodSecurity:      true,
		ReadOnlyRootFS:          true,
		WakeAuthTokenConfigured: true,
		DLPResponseScrubbing:    true,
		MaxEnvironmentTTLHours:  24,
		SovereignRegionPinned:   true,
	}

	stdRep, err := EvaluateLockdownProfile(LockdownProfileStandard, ClusterPosture{NonRootPodSecurity: true})
	require.NoError(t, err)
	assert.True(t, stdRep.Passed)

	regFail, err := EvaluateLockdownProfile(LockdownProfileRegulated, ClusterPosture{NonRootPodSecurity: true, MaxEnvironmentTTLHours: 120})
	require.NoError(t, err)
	assert.False(t, regFail.Passed)

	sovFail, err := EvaluateLockdownProfile(LockdownProfileSovereignCell, ClusterPosture{
		NetworkPolicyEgressDeny: true,
		NonRootPodSecurity:      true,
		ReadOnlyRootFS:          true,
		WakeAuthTokenConfigured: true,
		DLPResponseScrubbing:    true,
		MaxEnvironmentTTLHours:  48,
		SovereignRegionPinned:   false,
	})
	require.NoError(t, err)
	assert.False(t, sovFail.Passed)

	sovPass, err := EvaluateLockdownProfile(LockdownProfileSovereignCell, full)
	require.NoError(t, err)
	assert.True(t, sovPass.Passed)

	var buf bytes.Buffer
	require.NoError(t, FormatLockdownTable(&buf, sovPass))
	assert.Contains(t, buf.String(), "sovereign_cell (PASS)")
	buf.Reset()
	require.NoError(t, FormatLockdownJSON(&buf, sovPass))
	assert.Contains(t, buf.String(), `"passed": true`)

	dir := t.TempDir()
	path := filepath.Join(dir, "posture.yaml")
	require.NoError(t, os.WriteFile(path, []byte("nonRootPodSecurity: true\nmaxEnvironmentTTLHours: 24\n"), 0o600))
	loaded, err := LoadClusterPostureFile(path)
	require.NoError(t, err)
	assert.True(t, loaded.NonRootPodSecurity)
	assert.Equal(t, 24, loaded.MaxEnvironmentTTLHours)
}
