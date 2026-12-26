package dorisoverlay

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/divergedev/diverge/api/v1alpha1"
	pkgdb "github.com/divergedev/diverge/pkg/database"
	"github.com/divergedev/diverge/pkg/registry"
)

type fakeExecutor struct {
	execCalls   []string
	queryCalls  []string
	execErrAt   int
	execErr     error
	queryResult []string
	queryErr    error
}

func (f *fakeExecutor) Exec(_ context.Context, sql string) error {
	f.execCalls = append(f.execCalls, sql)
	if f.execErrAt > 0 && len(f.execCalls) == f.execErrAt {
		return f.execErr
	}
	return nil
}

func (f *fakeExecutor) QueryStrings(_ context.Context, sql string) ([]string, error) {
	f.queryCalls = append(f.queryCalls, sql)
	if f.queryErr != nil {
		return nil, f.queryErr
	}
	return f.queryResult, nil
}

func newTestEnv(name string, annotations map[string]string) *v1alpha1.Environment {
	return &v1alpha1.Environment{
		ObjectMeta: metav1.ObjectMeta{
			Name:        name,
			Namespace:   "default",
			Annotations: annotations,
		},
	}
}

func TestProvider_Registered(t *testing.T) {
	assert.True(t, pkgdb.Providers.Has(ProviderName))
	p, err := pkgdb.Providers.Create(ProviderName, registry.Deps{})
	require.NoError(t, err)
	require.NotNil(t, p)
	typed, ok := p.(*Provider)
	require.True(t, ok)
	assert.Equal(t, ProviderName, typed.ProviderName())
}

func TestProvider_Provision_SortedZeroCopyViews(t *testing.T) {
	exec := &fakeExecutor{}
	p := &Provider{
		SourceDatabase: "analytics_seed",
		SeedTables:     []string{"events", "accounts", "events", "orders"},
		Host:           "doris-fe.internal",
		Executor:       exec,
	}

	res, err := p.Provision(context.Background(), newTestEnv("pr-21", nil))
	require.NoError(t, err)
	require.NotNil(t, res)

	assert.True(t, res.Ready)
	assert.True(t, res.SetupSQLExecuted)
	assert.Equal(t, "analytics_prv_pr_21", res.EnvVars["DIVERGE_DORIS_DATABASE"])
	assert.Equal(t, "analytics_seed", res.EnvVars["DIVERGE_DORIS_SOURCE_SEED"])
	assert.Equal(t, "doris-fe.internal", res.EnvVars["DORIS_HOST"])
	assert.Equal(t, "9030", res.EnvVars["DORIS_PORT"])

	expected := []string{
		"CREATE DATABASE IF NOT EXISTS `analytics_prv_pr_21`;",
		"CREATE VIEW IF NOT EXISTS `analytics_prv_pr_21`.`accounts` AS SELECT * FROM `analytics_seed`.`accounts`;",
		"CREATE VIEW IF NOT EXISTS `analytics_prv_pr_21`.`events` AS SELECT * FROM `analytics_seed`.`events`;",
		"CREATE VIEW IF NOT EXISTS `analytics_prv_pr_21`.`orders` AS SELECT * FROM `analytics_seed`.`orders`;",
	}
	assert.Equal(t, expected, exec.execCalls)
}

func TestProvider_Provision_NilExecutorAndAnnotationOverrides(t *testing.T) {
	p := &Provider{
		SourceDatabase: "default_seed",
		SeedTables:     []string{"old_tbl"},
		Port:           "19030",
	}
	env := newTestEnv("feat-reports", map[string]string{
		AnnotationSourceDatabase: "metrics_seed",
		AnnotationSeedTables:     "zeta, alpha, ",
	})

	res, err := p.Provision(context.Background(), env)
	require.NoError(t, err)
	require.NotNil(t, res)

	assert.True(t, res.Ready)
	assert.False(t, res.SetupSQLExecuted)
	assert.Equal(t, "metrics_prv_feat_reports", res.EnvVars["DIVERGE_DORIS_DATABASE"])
	assert.Equal(t, "metrics_seed", res.EnvVars["DIVERGE_DORIS_SOURCE_SEED"])
	assert.Equal(t,
		"CREATE DATABASE IF NOT EXISTS `metrics_prv_feat_reports`;\n"+
			"CREATE VIEW IF NOT EXISTS `metrics_prv_feat_reports`.`alpha` AS SELECT * FROM `metrics_seed`.`alpha`;\n"+
			"CREATE VIEW IF NOT EXISTS `metrics_prv_feat_reports`.`zeta` AS SELECT * FROM `metrics_seed`.`zeta`;",
		res.SetupSQL,
	)
}

func TestProvider_Provision_ValidationFailures(t *testing.T) {
	exec := &fakeExecutor{}

	// Reject nil environment.
	p := &Provider{SourceDatabase: "analytics_seed", Executor: exec}
	_, err := p.Provision(context.Background(), nil)
	require.Error(t, err)

	// Reject non-_seed database.
	pBadSeed := &Provider{SourceDatabase: "prod_warehouse", Executor: exec}
	_, err = pBadSeed.Provision(context.Background(), newTestEnv("pr-1", nil))
	require.Error(t, err)
	assert.Empty(t, exec.execCalls)

	// Reject invalid table identifiers.
	for _, badTbl := range []string{"events; DROP DATABASE prod", "Events", "my-table", "1table", "tbl`x", ""} {
		t.Run("table_"+badTbl, func(t *testing.T) {
			pBadTbl := &Provider{
				SourceDatabase: "analytics_seed",
				SeedTables:     []string{badTbl},
				Executor:       exec,
			}
			_, err := pBadTbl.Provision(context.Background(), newTestEnv("pr-1", nil))
			require.Error(t, err)
			assert.Empty(t, exec.execCalls)
		})
	}

	// Propagate executor failure.
	pErr := &Provider{
		SourceDatabase: "analytics_seed",
		SeedTables:     []string{"events"},
		Executor:       &fakeExecutor{execErrAt: 2, execErr: errors.New("doris fe unavailable")},
	}
	_, err = pErr.Provision(context.Background(), newTestEnv("pr-1", nil))
	require.Error(t, err)
}

func TestProvider_Teardown(t *testing.T) {
	exec := &fakeExecutor{}
	p := &Provider{SourceDatabase: "analytics_seed", Executor: exec}

	// Nil env is idempotent no-op.
	require.NoError(t, p.Teardown(context.Background(), nil))
	assert.Empty(t, exec.execCalls)

	// Drops database with FORCE.
	require.NoError(t, p.Teardown(context.Background(), newTestEnv("pr-21", nil)))
	assert.Equal(t, []string{"DROP DATABASE IF EXISTS `analytics_prv_pr_21` FORCE;"}, exec.execCalls)

	// Nil executor is safe no-op after validation.
	pNoExec := &Provider{SourceDatabase: "analytics_seed"}
	require.NoError(t, pNoExec.Teardown(context.Background(), newTestEnv("pr-21", nil)))

	// Invalid seed fails closed.
	pBad := &Provider{SourceDatabase: "prod", Executor: exec}
	require.Error(t, pBad.Teardown(context.Background(), newTestEnv("pr-21", nil)))

	// Executor error propagates.
	pErr := &Provider{
		SourceDatabase: "analytics_seed",
		Executor:       &fakeExecutor{execErrAt: 1, execErr: errors.New("timeout")},
	}
	require.Error(t, pErr.Teardown(context.Background(), newTestEnv("pr-21", nil)))
}

func TestProvider_Status(t *testing.T) {
	pNoExec := &Provider{SourceDatabase: "analytics_seed"}
	st, err := pNoExec.Status(context.Background(), newTestEnv("pr-9", nil))
	require.NoError(t, err)
	assert.False(t, st.Provisioned)
	assert.Equal(t, "analytics_prv_pr_9", st.SchemaName)

	execFound := &fakeExecutor{queryResult: []string{"analytics_prv_pr_9"}}
	pFound := &Provider{SourceDatabase: "analytics_seed", Executor: execFound}
	st, err = pFound.Status(context.Background(), newTestEnv("pr-9", nil))
	require.NoError(t, err)
	assert.True(t, st.Provisioned)
	assert.Equal(t, "analytics_prv_pr_9", st.SchemaName)

	execMissing := &fakeExecutor{queryResult: []string{}}
	pMissing := &Provider{SourceDatabase: "analytics_seed", Executor: execMissing}
	st, err = pMissing.Status(context.Background(), newTestEnv("pr-9", nil))
	require.NoError(t, err)
	assert.False(t, st.Provisioned)

	_, err = pFound.Status(context.Background(), nil)
	require.Error(t, err)
}
