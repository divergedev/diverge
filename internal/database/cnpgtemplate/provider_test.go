package cnpgtemplate

import (
	"context"
	"errors"
	"net/url"
	"strings"
	"testing"
	"time"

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
	execErrAt   int // 1-indexed; 0 means no error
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

func TestProvider_Provision_NilExecutorReturnsSetupSQL(t *testing.T) {
	p := &Provider{
		SourceDatabase: "app_seed",
		Host:           "pg.internal",
		Port:           "5432",
		SSLMode:        "verify-full",
	}
	env := newTestEnv("pr-42", nil)

	res, err := p.Provision(context.Background(), env)
	require.NoError(t, err)
	require.NotNil(t, res)

	assert.True(t, res.Ready)
	assert.False(t, res.SetupSQLExecuted)
	assert.Equal(t, "app_prv_pr_42", res.EnvVars["DIVERGE_DB_BRANCH_NAME"])
	assert.Equal(t, "app_seed", res.EnvVars["DIVERGE_DB_SOURCE_SEED"])
	assert.Equal(t, res.DSN, res.EnvVars["DATABASE_URL"])

	parsed, err := url.Parse(res.DSN)
	require.NoError(t, err)
	assert.Equal(t, "postgres", parsed.Scheme)
	assert.Equal(t, "pg.internal:5432", parsed.Host)
	assert.Equal(t, "/app_prv_pr_42", parsed.Path)
	assert.Equal(t, "verify-full", parsed.Query().Get("sslmode"))
	assert.Equal(t, "diverge_prv_pr_42", parsed.User.Username())

	cred, hasCred := parsed.User.Password()
	require.True(t, hasCred)
	assert.Len(t, cred, passwordRandomLen*2)

	// SetupSQL carries exact SQL statements for external controller execution.
	assert.Contains(t, res.SetupSQL, `CREATE DATABASE "app_prv_pr_42" TEMPLATE "app_seed";`)
	assert.Contains(t, res.SetupSQL, `CREATE ROLE "diverge_prv_pr_42" LOGIN PASSWORD '`+cred+`';`)
	assert.Contains(t, res.SetupSQL, `GRANT CONNECT, TEMP ON DATABASE "app_prv_pr_42" TO "diverge_prv_pr_42";`)

	// Credential must never appear in Message.
	assert.NotContains(t, res.Message, cred)
}

func TestProvider_Provision_WithExecutorAndAnnotationOverride(t *testing.T) {
	exec := &fakeExecutor{}
	p := &Provider{
		SourceDatabase: "default_seed",
		AdminDSN:       "postgres://admin@db-host:6432/postgres?sslmode=disable",
		Executor:       exec,
	}
	env := newTestEnv("pr-99", map[string]string{
		AnnotationSourceDatabase: "billing_seed",
	})

	res, err := p.Provision(context.Background(), env)
	require.NoError(t, err)
	require.NotNil(t, res)

	assert.True(t, res.Ready)
	assert.True(t, res.SetupSQLExecuted)
	assert.Equal(t, p.AdminDSN, res.AdminDSN)
	require.Len(t, exec.execCalls, 3)
	assert.Equal(t, `CREATE DATABASE "billing_prv_pr_99" TEMPLATE "billing_seed";`, exec.execCalls[0])
	assert.True(t, strings.HasPrefix(exec.execCalls[1], `CREATE ROLE "diverge_prv_pr_99" LOGIN PASSWORD '`))
	assert.Equal(t, `GRANT CONNECT, TEMP ON DATABASE "billing_prv_pr_99" TO "diverge_prv_pr_99";`, exec.execCalls[2])

	parsed, err := url.Parse(res.DSN)
	require.NoError(t, err)
	assert.Equal(t, "db-host:6432", parsed.Host)
	assert.Equal(t, "disable", parsed.Query().Get("sslmode"))
	cred, _ := parsed.User.Password()

	assert.NotContains(t, res.Message, cred)
	assert.NotContains(t, res.SetupSQL, cred, "executed SetupSQL must redact generated credential")
	assert.Contains(t, res.SetupSQL, redactedCredential)
}

func TestProvider_Provision_UniqueCredentialsPerCall(t *testing.T) {
	p := &Provider{SourceDatabase: "app_seed"}
	env := newTestEnv("pr-7", nil)

	r1, err := p.Provision(context.Background(), env)
	require.NoError(t, err)
	r2, err := p.Provision(context.Background(), env)
	require.NoError(t, err)

	u1, err := url.Parse(r1.DSN)
	require.NoError(t, err)
	u2, err := url.Parse(r2.DSN)
	require.NoError(t, err)
	c1, _ := u1.User.Password()
	c2, _ := u2.User.Password()
	assert.NotEqual(t, c1, c2)
}

func TestProvider_Provision_RejectsInvalidSeeds(t *testing.T) {
	invalidSeeds := []string{
		"",
		"prod",
		"tenant_main",
		"app_seed; DROP DATABASE prod; --",
		"APP_seed",
		"app-db_seed",
	}

	for _, seed := range invalidSeeds {
		t.Run("seed_"+seed, func(t *testing.T) {
			exec := &fakeExecutor{}
			p := &Provider{SourceDatabase: seed, Executor: exec}
			res, err := p.Provision(context.Background(), newTestEnv("pr-1", nil))
			require.Error(t, err)
			assert.Nil(t, res)
			assert.Empty(t, exec.execCalls, "must fail closed before executing SQL")
		})
	}

	p := &Provider{SourceDatabase: "app_seed"}
	res, err := p.Provision(context.Background(), nil)
	require.Error(t, err)
	assert.Nil(t, res)
}

func TestProvider_Provision_ExecutorErrorDoesNotLeakCredential(t *testing.T) {
	exec := &fakeExecutor{
		execErrAt: 2,
		execErr:   errors.New("permission denied"),
	}
	p := &Provider{SourceDatabase: "app_seed", Executor: exec}

	res, err := p.Provision(context.Background(), newTestEnv("pr-5", nil))
	require.Error(t, err)
	assert.Nil(t, res)
	assert.Contains(t, err.Error(), "setup step 2")
	assert.NotContains(t, err.Error(), "PASSWORD")
	assert.NotContains(t, err.Error(), "CREATE ROLE")
}

func TestProvider_Teardown(t *testing.T) {
	exec := &fakeExecutor{}
	p := &Provider{SourceDatabase: "app_seed", Executor: exec}

	// Nil env is an idempotent no-op.
	require.NoError(t, p.Teardown(context.Background(), nil))
	assert.Empty(t, exec.execCalls)

	// Normal teardown executes DROP DATABASE WITH (FORCE) and DROP ROLE.
	require.NoError(t, p.Teardown(context.Background(), newTestEnv("pr-42", nil)))
	require.Equal(t, []string{
		`DROP DATABASE IF EXISTS "app_prv_pr_42" WITH (FORCE);`,
		`DROP ROLE IF EXISTS "diverge_prv_pr_42";`,
	}, exec.execCalls)

	// Nil executor is a safe no-op after validation.
	pNoExec := &Provider{SourceDatabase: "app_seed"}
	require.NoError(t, pNoExec.Teardown(context.Background(), newTestEnv("pr-42", nil)))

	// Invalid seed fails closed.
	pBad := &Provider{SourceDatabase: "prod", Executor: exec}
	require.Error(t, pBad.Teardown(context.Background(), newTestEnv("pr-42", nil)))

	// Executor error propagates.
	pErr := &Provider{
		SourceDatabase: "app_seed",
		Executor:       &fakeExecutor{execErrAt: 1, execErr: errors.New("connection refused")},
	}
	require.Error(t, pErr.Teardown(context.Background(), newTestEnv("pr-42", nil)))
}

func TestProvider_Status(t *testing.T) {
	pNoExec := &Provider{SourceDatabase: "app_seed"}
	st, err := pNoExec.Status(context.Background(), newTestEnv("pr-12", nil))
	require.NoError(t, err)
	assert.False(t, st.Provisioned)
	assert.Equal(t, "app_prv_pr_12", st.SchemaName)

	execFound := &fakeExecutor{queryResult: []string{"app_prv_pr_12"}}
	pFound := &Provider{SourceDatabase: "app_seed", Executor: execFound}
	st, err = pFound.Status(context.Background(), newTestEnv("pr-12", nil))
	require.NoError(t, err)
	assert.True(t, st.Provisioned)
	assert.Equal(t, "app_prv_pr_12", st.SchemaName)

	execMissing := &fakeExecutor{queryResult: []string{}}
	pMissing := &Provider{SourceDatabase: "app_seed", Executor: execMissing}
	st, err = pMissing.Status(context.Background(), newTestEnv("pr-12", nil))
	require.NoError(t, err)
	assert.False(t, st.Provisioned)

	_, err = pFound.Status(context.Background(), nil)
	require.Error(t, err)
}

func TestProvider_SweepOrphanedBranches(t *testing.T) {
	now := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)

	t.Run("requires executor", func(t *testing.T) {
		p := &Provider{SourceDatabase: "app_seed"}
		_, err := p.SweepOrphanedBranches(context.Background(), nil, time.Hour)
		require.Error(t, err)
	})

	t.Run("drops only inactive scoped orphans", func(t *testing.T) {
		exec := &fakeExecutor{
			queryResult: []string{
				"app_prv_active",
				"app_prv_orphan_1",
				"app_prv_young",
				"billing_prv_other_seed",
				"prod",
				"app_prv_bad;inject",
			},
		}
		timestamps := map[string]time.Time{
			"app_prv_active":   now.Add(-48 * time.Hour),
			"app_prv_orphan_1": now.Add(-10 * time.Hour),
			"app_prv_young":    now.Add(-2 * time.Hour),
		}
		p := &Provider{
			SourceDatabase: "app_seed",
			Executor:       exec,
			Now:            func() time.Time { return now },
			LookupCreatedAt: func(_ context.Context, dbName string) (time.Time, bool) {
				ts, ok := timestamps[dbName]
				return ts, ok
			},
		}

		dropped, err := p.SweepOrphanedBranches(
			context.Background(),
			map[string]bool{"active": true},
			2*time.Hour,
		)
		require.NoError(t, err)
		assert.Equal(t, []string{"app_prv_orphan_1"}, dropped)
		assert.Equal(t, []string{`DROP DATABASE IF EXISTS "app_prv_orphan_1" WITH (FORCE);`}, exec.execCalls)
	})

	t.Run("without LookupCreatedAt and SourceDatabase infers active match", func(t *testing.T) {
		exec := &fakeExecutor{
			queryResult: []string{"app_prv_pr_1", "app_prv_pr_2"},
		}
		p := &Provider{
			Executor: exec,
			Now:      func() time.Time { return now },
		}

		dropped, err := p.SweepOrphanedBranches(
			context.Background(),
			map[string]bool{"pr-1": true},
			time.Hour,
		)
		require.NoError(t, err)
		assert.Equal(t, []string{"app_prv_pr_2"}, dropped)
		assert.Equal(t, []string{`DROP DATABASE IF EXISTS "app_prv_pr_2" WITH (FORCE);`}, exec.execCalls)
	})
}
