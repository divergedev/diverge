package database

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestValidateSeedDatabaseName(t *testing.T) {
	tests := []struct {
		name    string
		input   string
		wantErr bool
	}{
		{name: "simple seed", input: "app_seed"},
		{name: "multi word seed", input: "patient_portal_v2_seed"},
		{name: "single letter prefix", input: "a_seed"},
		{name: "max length 51 chars", input: "a" + strings.Repeat("b", 45) + "_seed"},
		{name: "too long 52 chars", input: "a" + strings.Repeat("b", 46) + "_seed", wantErr: true},
		{name: "empty", input: "", wantErr: true},
		{name: "prod rejected", input: "prod", wantErr: true},
		{name: "tenant_main rejected", input: "tenant_main", wantErr: true},
		{name: "missing seed suffix", input: "app_db", wantErr: true},
		{name: "seed suffix only", input: "_seed", wantErr: true},
		{name: "uppercase rejected", input: "App_seed", wantErr: true},
		{name: "hyphen rejected", input: "app-db_seed", wantErr: true},
		{name: "leading digit rejected", input: "1app_seed", wantErr: true},
		{name: "sql injection semicolon", input: "app_seed; DROP DATABASE prod; --", wantErr: true},
		{name: "sql injection quote", input: `app"_seed`, wantErr: true},
		{name: "trailing newline rejected", input: "app_seed\n", wantErr: true},
		{name: "leading space rejected", input: " app_seed", wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := ValidateSeedDatabaseName(tt.input)
			if tt.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
		})
	}
}

func TestValidateBranchIdentifier(t *testing.T) {
	tests := []struct {
		name    string
		input   string
		wantErr bool
	}{
		{name: "valid simple", input: "app_prv_pr_42"},
		{name: "valid role", input: "diverge_prv_feat_123"},
		{name: "valid max 63 chars", input: "a" + strings.Repeat("b", 62)},
		{name: "too long 64 chars", input: "a" + strings.Repeat("b", 63), wantErr: true},
		{name: "empty", input: "", wantErr: true},
		{name: "leading digit", input: "1table", wantErr: true},
		{name: "leading underscore", input: "_table", wantErr: true},
		{name: "uppercase", input: "Users", wantErr: true},
		{name: "hyphen", input: "my-table", wantErr: true},
		{name: "sql injection", input: "users; DROP TABLE accounts", wantErr: true},
		{name: "backtick injection", input: "users`", wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := ValidateBranchIdentifier(tt.input)
			if tt.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
		})
	}
}

func TestBranchDatabaseName(t *testing.T) {
	assert.Equal(t, "app_prv_pr_42", BranchDatabaseName("app_seed", "pr-42"))
	assert.Equal(t, "billing_prv_feat_auth_12", BranchDatabaseName("billing_seed", "feat/Auth.12"))
	assert.Equal(t, "app_prv_env", BranchDatabaseName("app_seed", "---"))
	assert.Equal(t, "db_prv_pr_1", BranchDatabaseName("", "pr-1"))
	assert.Equal(t, "db_123_prv_pr_1", BranchDatabaseName("123_seed", "pr-1"))

	longEnv := strings.Repeat("very-long-feature-branch-name-", 4)
	n1 := BranchDatabaseName("analytics_warehouse_seed", longEnv)
	n2 := BranchDatabaseName("analytics_warehouse_seed", longEnv)
	n3 := BranchDatabaseName("analytics_warehouse_seed", longEnv+"-other")

	assert.Equal(t, n1, n2, "must be deterministic")
	assert.NotEqual(t, n1, n3, "distinct inputs must produce distinct hashes")
	assert.LessOrEqual(t, len(n1), 63)
	assert.Contains(t, n1, "_prv_")
	require.NoError(t, ValidateBranchIdentifier(n1))

	// Extreme seed prefix length still stays within 63 chars and valid.
	hugeSeed := strings.Repeat("a", 80) + "_seed"
	nHuge := BranchDatabaseName(hugeSeed, longEnv)
	assert.LessOrEqual(t, len(nHuge), 63)
	assert.Contains(t, nHuge, "_prv_")
	require.NoError(t, ValidateBranchIdentifier(nHuge))
}

func TestBranchRoleName(t *testing.T) {
	assert.Equal(t, "diverge_prv_pr_42", BranchRoleName("PR-42"))
	assert.Equal(t, "diverge_prv_env", BranchRoleName(""))

	longEnv := strings.Repeat("feature-branch-", 6)
	r1 := BranchRoleName(longEnv)
	r2 := BranchRoleName(longEnv)
	r3 := BranchRoleName(longEnv + "-v2")

	assert.Equal(t, r1, r2)
	assert.NotEqual(t, r1, r3)
	assert.LessOrEqual(t, len(r1), 63)
	assert.True(t, strings.HasPrefix(r1, "diverge_prv_"))
	require.NoError(t, ValidateBranchIdentifier(r1))
}

func TestIsOrphanedBranch(t *testing.T) {
	now := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	maxTTL := 24 * time.Hour

	active := map[string]bool{
		"app_prv_active": true,
	}

	assert.False(t, IsOrphanedBranch("app_prv_active", now.Add(-48*time.Hour), now, maxTTL, active), "active branch must not be orphaned")
	assert.False(t, IsOrphanedBranch("app_prv_recent", now.Add(-24*time.Hour), now, maxTTL, active), "branch within maxTTL + 1h grace must not be orphaned")
	assert.False(t, IsOrphanedBranch("app_prv_exact_boundary", now.Add(-25*time.Hour), now, maxTTL, active), "branch at exact maxTTL + 1h boundary must not be orphaned")
	assert.True(t, IsOrphanedBranch("app_prv_expired", now.Add(-25*time.Hour-time.Second), now, maxTTL, active), "inactive branch past maxTTL + 1h must be orphaned")
	assert.False(t, IsOrphanedBranch("app_seed", now.Add(-72*time.Hour), now, maxTTL, active), "non-_prv_ database must never be orphaned")
	assert.False(t, IsOrphanedBranch("prod", now.Add(-72*time.Hour), now, maxTTL, active), "production database must never be orphaned")
	assert.False(t, IsOrphanedBranch("app_prv_", now.Add(-72*time.Hour), now, maxTTL, active), "empty suffix must not match")
	assert.False(t, IsOrphanedBranch("_prv_foo", now.Add(-72*time.Hour), now, maxTTL, active), "empty prefix must not match")
	assert.False(t, IsOrphanedBranch("app_prv_bad;drop", now.Add(-72*time.Hour), now, maxTTL, active), "invalid identifier must never match")
	assert.False(t, IsOrphanedBranch("app_prv_unknown_time", time.Time{}, now, maxTTL, active), "zero creation time must not be orphaned")
	assert.True(t, IsOrphanedBranch("app_prv_neg_ttl", now.Add(-2*time.Hour), now, -1*time.Hour, nil), "negative maxTTL clamps to 0 with 1h grace")
}
