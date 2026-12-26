package cnpgtemplate

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"net"
	"net/url"
	"strings"
	"time"

	"github.com/divergedev/diverge/api/v1alpha1"
	pkgdb "github.com/divergedev/diverge/pkg/database"
)

const (
	// ProviderName is the registered name of the CNPG template database provider.
	ProviderName = "cnpg-template-db"

	// AnnotationSourceDatabase overrides the configured synthetic *_seed source database.
	AnnotationSourceDatabase = "divergedev.com/db-source-database"

	defaultPort        = "5432"
	defaultSSLMode     = "require"
	passwordRandomLen  = 24
	redactedCredential = "<redacted>"
)

// SQLExecutor executes PostgreSQL DDL/DML statements and string-list queries.
type SQLExecutor interface {
	Exec(ctx context.Context, sql string) error
	QueryStrings(ctx context.Context, sql string) ([]string, error)
}

// Provider implements ephemeral PostgreSQL database branching using
// CREATE DATABASE ... TEMPLATE "<source_seed>".
type Provider struct {
	// SourceDatabase is the default synthetic-only *_seed template database.
	SourceDatabase string

	// AdminDSN is an optional PostgreSQL admin DSN forwarded to DatabaseResult.AdminDSN
	// and used to derive Host/Port/SSLMode when Host is unset.
	AdminDSN string

	// Host, Port, and SSLMode configure the generated preview DATABASE_URL.
	Host    string
	Port    string
	SSLMode string

	// Executor runs generated SQL in-process when non-nil. When nil, Provision
	// returns SetupSQL with SetupSQLExecuted: false for external controller execution.
	Executor SQLExecutor

	// LookupCreatedAt optionally supplies branch creation timestamps for SweepOrphanedBranches.
	// When nil, any inactive *_prv_* branch matching this provider's seed prefix is eligible for sweeping.
	LookupCreatedAt func(ctx context.Context, branchDB string) (time.Time, bool)

	// Now overrides time.Now in tests.
	Now func() time.Time
}

var _ pkgdb.DatabaseProvider = (*Provider)(nil)

// ProviderName returns the canonical provider name ("cnpg-template-db").
func (p *Provider) ProviderName() string {
	return ProviderName
}

func (p *Provider) now() time.Time {
	if p.Now != nil {
		return p.Now()
	}
	return time.Now()
}

func (p *Provider) resolveSourceDatabase(env *v1alpha1.Environment) (string, error) {
	source := strings.TrimSpace(p.SourceDatabase)
	if env != nil {
		if ann := strings.TrimSpace(env.Annotations[AnnotationSourceDatabase]); ann != "" {
			source = ann
		}
	}
	if err := pkgdb.ValidateSeedDatabaseName(source); err != nil {
		return "", fmt.Errorf("%s: %w", ProviderName, err)
	}
	return source, nil
}

func quoteIdent(ident string) string {
	return `"` + strings.ReplaceAll(ident, `"`, `""`) + `"`
}

func quoteLiteral(val string) string {
	return `'` + strings.ReplaceAll(val, `'`, `''`) + `'`
}

func generatePassword() (string, error) {
	buf := make([]byte, passwordRandomLen)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("failed to generate branch role credential: %w", err)
	}
	return hex.EncodeToString(buf), nil
}

func (p *Provider) buildDSN(role, credential, branchDB string) string {
	host := strings.TrimSpace(p.Host)
	port := strings.TrimSpace(p.Port)
	sslMode := strings.TrimSpace(p.SSLMode)

	if host == "" && strings.TrimSpace(p.AdminDSN) != "" {
		if parsed, err := url.Parse(strings.TrimSpace(p.AdminDSN)); err == nil {
			host = parsed.Hostname()
			if port == "" {
				port = parsed.Port()
			}
			if sslMode == "" {
				sslMode = parsed.Query().Get("sslmode")
			}
		}
	}
	if host == "" {
		host = "localhost"
	}
	if port == "" {
		port = defaultPort
	}
	if sslMode == "" {
		sslMode = defaultSSLMode
	}

	q := url.Values{}
	q.Set("sslmode", sslMode)
	u := url.URL{
		Scheme:   "postgres",
		User:     url.UserPassword(role, credential),
		Host:     net.JoinHostPort(host, port),
		Path:     "/" + branchDB,
		RawQuery: q.Encode(),
	}
	return u.String()
}

func buildProvisionStatements(sourceSeed, branchDB, role, credential string) []string {
	qBranch := quoteIdent(branchDB)
	qSeed := quoteIdent(sourceSeed)
	qRole := quoteIdent(role)
	return []string{
		fmt.Sprintf("CREATE DATABASE %s TEMPLATE %s;", qBranch, qSeed),
		fmt.Sprintf("CREATE ROLE %s LOGIN PASSWORD %s;", qRole, quoteLiteral(credential)),
		fmt.Sprintf("GRANT CONNECT, TEMP ON DATABASE %s TO %s;", qBranch, qRole),
	}
}

// Provision creates a template-cloned preview database and dedicated login role.
func (p *Provider) Provision(ctx context.Context, env *v1alpha1.Environment) (*pkgdb.DatabaseResult, error) {
	if env == nil {
		return nil, fmt.Errorf("%s: environment must not be nil", ProviderName)
	}

	sourceSeed, err := p.resolveSourceDatabase(env)
	if err != nil {
		return nil, err
	}

	branchDB := pkgdb.BranchDatabaseName(sourceSeed, env.Name)
	if err := pkgdb.ValidateBranchIdentifier(branchDB); err != nil {
		return nil, fmt.Errorf("%s: %w", ProviderName, err)
	}
	role := pkgdb.BranchRoleName(env.Name)
	if err := pkgdb.ValidateBranchIdentifier(role); err != nil {
		return nil, fmt.Errorf("%s: %w", ProviderName, err)
	}

	credential, err := generatePassword()
	if err != nil {
		return nil, fmt.Errorf("%s: %w", ProviderName, err)
	}

	stmts := buildProvisionStatements(sourceSeed, branchDB, role, credential)
	dsn := p.buildDSN(role, credential, branchDB)
	envVars := map[string]string{
		"DATABASE_URL":           dsn,
		"DIVERGE_DB_BRANCH_NAME": branchDB,
		"DIVERGE_DB_SOURCE_SEED": sourceSeed,
	}

	if p.Executor == nil {
		return &pkgdb.DatabaseResult{
			DSN:              dsn,
			AdminDSN:         p.AdminDSN,
			EnvVars:          envVars,
			SetupSQL:         strings.Join(stmts, "\n"),
			SetupSQLExecuted: false,
			Ready:            true,
			Message:          fmt.Sprintf("Prepared template database branch %s from seed %s", branchDB, sourceSeed),
		}, nil
	}

	for i, stmt := range stmts {
		if err := p.Executor.Exec(ctx, stmt); err != nil {
			// Never include raw SQL or credentials in returned errors.
			return nil, fmt.Errorf("%s: failed executing setup step %d for branch %s: %w", ProviderName, i+1, branchDB, err)
		}
	}

	redactedStmts := buildProvisionStatements(sourceSeed, branchDB, role, redactedCredential)
	return &pkgdb.DatabaseResult{
		DSN:              dsn,
		AdminDSN:         p.AdminDSN,
		EnvVars:          envVars,
		SetupSQL:         strings.Join(redactedStmts, "\n"),
		SetupSQLExecuted: true,
		Ready:            true,
		Message:          fmt.Sprintf("Provisioned template database branch %s from seed %s", branchDB, sourceSeed),
	}, nil
}

// Teardown idempotently drops the preview branch database and its login role.
func (p *Provider) Teardown(ctx context.Context, env *v1alpha1.Environment) error {
	if env == nil {
		return nil
	}

	sourceSeed, err := p.resolveSourceDatabase(env)
	if err != nil {
		return err
	}

	branchDB := pkgdb.BranchDatabaseName(sourceSeed, env.Name)
	if err := pkgdb.ValidateBranchIdentifier(branchDB); err != nil {
		return fmt.Errorf("%s: %w", ProviderName, err)
	}
	role := pkgdb.BranchRoleName(env.Name)
	if err := pkgdb.ValidateBranchIdentifier(role); err != nil {
		return fmt.Errorf("%s: %w", ProviderName, err)
	}

	if p.Executor == nil {
		return nil
	}

	stmts := []string{
		fmt.Sprintf("DROP DATABASE IF EXISTS %s WITH (FORCE);", quoteIdent(branchDB)),
		fmt.Sprintf("DROP ROLE IF EXISTS %s;", quoteIdent(role)),
	}
	for i, stmt := range stmts {
		if err := p.Executor.Exec(ctx, stmt); err != nil {
			return fmt.Errorf("%s: failed executing teardown step %d for branch %s: %w", ProviderName, i+1, branchDB, err)
		}
	}
	return nil
}

// Status reports whether the preview branch database currently exists.
func (p *Provider) Status(ctx context.Context, env *v1alpha1.Environment) (*pkgdb.DatabaseStatus, error) {
	if env == nil {
		return nil, fmt.Errorf("%s: environment must not be nil", ProviderName)
	}

	sourceSeed, err := p.resolveSourceDatabase(env)
	if err != nil {
		return nil, err
	}

	branchDB := pkgdb.BranchDatabaseName(sourceSeed, env.Name)
	if err := pkgdb.ValidateBranchIdentifier(branchDB); err != nil {
		return nil, fmt.Errorf("%s: %w", ProviderName, err)
	}

	if p.Executor == nil {
		return &pkgdb.DatabaseStatus{
			Provisioned: false,
			SchemaName:  branchDB,
			Message:     fmt.Sprintf("No SQL executor configured for template branch %s", branchDB),
		}, nil
	}

	query := fmt.Sprintf("SELECT datname FROM pg_database WHERE datname = %s;", quoteLiteral(branchDB))
	rows, err := p.Executor.QueryStrings(ctx, query)
	if err != nil {
		return nil, fmt.Errorf("%s: failed checking status for branch %s: %w", ProviderName, branchDB, err)
	}
	for _, row := range rows {
		if row == branchDB {
			return &pkgdb.DatabaseStatus{
				Provisioned: true,
				SchemaName:  branchDB,
				Message:     fmt.Sprintf("Template database branch %s is provisioned", branchDB),
			}, nil
		}
	}
	return &pkgdb.DatabaseStatus{
		Provisioned: false,
		SchemaName:  branchDB,
		Message:     fmt.Sprintf("Template database branch %s not found", branchDB),
	}, nil
}

// SweepOrphanedBranches queries existing *_prv_* databases, filters out active
// environments and branches still within maxAge + 1h, and drops orphaned databases.
func (p *Provider) SweepOrphanedBranches(ctx context.Context, activeEnvNames map[string]bool, maxAge time.Duration) ([]string, error) {
	if p.Executor == nil {
		return nil, fmt.Errorf("%s: SQL executor is required to sweep orphaned branches", ProviderName)
	}

	activeBranchDBs := make(map[string]bool)
	var scopedPrefix string
	if src := strings.TrimSpace(p.SourceDatabase); src != "" {
		if err := pkgdb.ValidateSeedDatabaseName(src); err != nil {
			return nil, fmt.Errorf("%s: %w", ProviderName, err)
		}
		scopedPrefix = strings.TrimSuffix(src, "_seed") + "_prv_"
		for envName, active := range activeEnvNames {
			if active {
				activeBranchDBs[pkgdb.BranchDatabaseName(src, envName)] = true
			}
		}
	}

	const listQuery = `SELECT datname FROM pg_database WHERE datistemplate = false AND datname LIKE '%\_prv\_%' ESCAPE '\' ORDER BY datname;`
	existing, err := p.Executor.QueryStrings(ctx, listQuery)
	if err != nil {
		return nil, fmt.Errorf("%s: failed listing preview branch databases: %w", ProviderName, err)
	}

	now := p.now()
	effectiveMaxAge := maxAge
	if effectiveMaxAge < 0 {
		effectiveMaxAge = 0
	}

	var dropped []string
	for _, dbName := range existing {
		if !pkgdb.IsBranchDatabaseName(dbName) {
			continue
		}
		if scopedPrefix != "" && !strings.HasPrefix(dbName, scopedPrefix) {
			continue
		}
		if scopedPrefix == "" {
			// Without a configured SourceDatabase, match active env names against the prefix inferred from dbName.
			idx := strings.Index(dbName, "_prv_")
			if idx > 0 {
				inferredSeed := dbName[:idx] + "_seed"
				for envName, active := range activeEnvNames {
					if active && pkgdb.BranchDatabaseName(inferredSeed, envName) == dbName {
						activeBranchDBs[dbName] = true
						break
					}
				}
			}
		}

		createdAt := now.Add(-(effectiveMaxAge + 2*time.Hour))
		if p.LookupCreatedAt != nil {
			ts, ok := p.LookupCreatedAt(ctx, dbName)
			if !ok {
				continue
			}
			createdAt = ts
		}

		if !pkgdb.IsOrphanedBranch(dbName, createdAt, now, effectiveMaxAge, activeBranchDBs) {
			continue
		}

		dropSQL := fmt.Sprintf("DROP DATABASE IF EXISTS %s WITH (FORCE);", quoteIdent(dbName))
		if err := p.Executor.Exec(ctx, dropSQL); err != nil {
			return dropped, fmt.Errorf("%s: failed dropping orphaned branch %s: %w", ProviderName, dbName, err)
		}
		dropped = append(dropped, dbName)
	}

	return dropped, nil
}
