package dorisoverlay

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/divergedev/diverge/api/v1alpha1"
	pkgdb "github.com/divergedev/diverge/pkg/database"
)

const (
	// ProviderName is the registered name of the Doris overlay database provider.
	ProviderName = "doris-overlay"

	// AnnotationSourceDatabase overrides the configured synthetic *_seed source database.
	AnnotationSourceDatabase = "divergedev.com/db-source-database"

	// AnnotationSeedTables optionally overrides the allowlisted read-only seed tables as CSV.
	AnnotationSeedTables = "divergedev.com/doris-seed-tables"

	defaultPort = "9030"
)

// SQLExecutor executes Apache Doris SQL statements and string-list queries.
type SQLExecutor interface {
	Exec(ctx context.Context, sql string) error
	QueryStrings(ctx context.Context, sql string) ([]string, error)
}

// Provider implements zero-copy read-only analytics overlay databases in Apache Doris
// backed by views pointing at allowlisted tables in a synthetic *_seed database.
type Provider struct {
	// SourceDatabase is the default synthetic-only *_seed database.
	SourceDatabase string

	// SeedTables is the allowlist of read-only seed table names exposed as views.
	SeedTables []string

	// Host and Port describe the Doris FE MySQL-protocol endpoint for EnvVars.
	Host string
	Port string

	// Executor runs generated SQL in-process when non-nil. When nil, Provision
	// returns SetupSQL with SetupSQLExecuted: false for external controller execution.
	Executor SQLExecutor
}

var _ pkgdb.DatabaseProvider = (*Provider)(nil)

// ProviderName returns the canonical provider name ("doris-overlay").
func (p *Provider) ProviderName() string {
	return ProviderName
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

func (p *Provider) resolveSeedTables(env *v1alpha1.Environment) ([]string, error) {
	raw := p.SeedTables
	if env != nil {
		if ann, ok := env.Annotations[AnnotationSeedTables]; ok {
			parts := strings.Split(ann, ",")
			raw = make([]string, 0, len(parts))
			for _, part := range parts {
				if trimmed := strings.TrimSpace(part); trimmed != "" {
					raw = append(raw, trimmed)
				}
			}
		}
	}

	seen := make(map[string]struct{}, len(raw))
	tables := make([]string, 0, len(raw))
	for _, tbl := range raw {
		trimmed := strings.TrimSpace(tbl)
		if err := pkgdb.ValidateBranchIdentifier(trimmed); err != nil {
			return nil, fmt.Errorf("%s: invalid seed table %q: %w", ProviderName, tbl, err)
		}
		if _, dup := seen[trimmed]; dup {
			continue
		}
		seen[trimmed] = struct{}{}
		tables = append(tables, trimmed)
	}
	sort.Strings(tables)
	return tables, nil
}

func quoteIdent(ident string) string {
	return "`" + strings.ReplaceAll(ident, "`", "``") + "`"
}

func quoteLiteral(val string) string {
	return "'" + strings.ReplaceAll(val, "'", "''") + "'"
}

// Provision creates an overlay database and zero-copy read-only views over
// the validated, deterministically sorted allowlist of seed tables.
func (p *Provider) Provision(ctx context.Context, env *v1alpha1.Environment) (*pkgdb.DatabaseResult, error) {
	if env == nil {
		return nil, fmt.Errorf("%s: environment must not be nil", ProviderName)
	}

	sourceSeed, err := p.resolveSourceDatabase(env)
	if err != nil {
		return nil, err
	}

	tables, err := p.resolveSeedTables(env)
	if err != nil {
		return nil, err
	}

	branchDB := pkgdb.BranchDatabaseName(sourceSeed, env.Name)
	if err := pkgdb.ValidateBranchIdentifier(branchDB); err != nil {
		return nil, fmt.Errorf("%s: %w", ProviderName, err)
	}

	qBranch := quoteIdent(branchDB)
	qSeed := quoteIdent(sourceSeed)
	stmts := make([]string, 0, 1+len(tables))
	stmts = append(stmts, fmt.Sprintf("CREATE DATABASE IF NOT EXISTS %s;", qBranch))
	for _, tbl := range tables {
		qTbl := quoteIdent(tbl)
		stmts = append(stmts, fmt.Sprintf("CREATE VIEW IF NOT EXISTS %s.%s AS SELECT * FROM %s.%s;", qBranch, qTbl, qSeed, qTbl))
	}

	envVars := map[string]string{
		"DIVERGE_DORIS_DATABASE":    branchDB,
		"DIVERGE_DORIS_SOURCE_SEED": sourceSeed,
	}
	if host := strings.TrimSpace(p.Host); host != "" {
		port := strings.TrimSpace(p.Port)
		if port == "" {
			port = defaultPort
		}
		envVars["DORIS_HOST"] = host
		envVars["DORIS_PORT"] = port
	}

	setupSQL := strings.Join(stmts, "\n")
	if p.Executor == nil {
		return &pkgdb.DatabaseResult{
			EnvVars:          envVars,
			SetupSQL:         setupSQL,
			SetupSQLExecuted: false,
			Ready:            true,
			Message:          fmt.Sprintf("Prepared Doris overlay database %s with %d read-only views from %s", branchDB, len(tables), sourceSeed),
		}, nil
	}

	for i, stmt := range stmts {
		if err := p.Executor.Exec(ctx, stmt); err != nil {
			return nil, fmt.Errorf("%s: failed executing setup step %d for overlay %s: %w", ProviderName, i+1, branchDB, err)
		}
	}

	return &pkgdb.DatabaseResult{
		EnvVars:          envVars,
		SetupSQL:         setupSQL,
		SetupSQLExecuted: true,
		Ready:            true,
		Message:          fmt.Sprintf("Provisioned Doris overlay database %s with %d read-only views from %s", branchDB, len(tables), sourceSeed),
	}, nil
}

// Teardown idempotently drops the Doris overlay database.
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

	if p.Executor == nil {
		return nil
	}

	dropSQL := fmt.Sprintf("DROP DATABASE IF EXISTS %s FORCE;", quoteIdent(branchDB))
	if err := p.Executor.Exec(ctx, dropSQL); err != nil {
		return fmt.Errorf("%s: failed dropping overlay %s: %w", ProviderName, branchDB, err)
	}
	return nil
}

// Status reports whether the Doris overlay database currently exists.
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
			Message:     fmt.Sprintf("No SQL executor configured for Doris overlay %s", branchDB),
		}, nil
	}

	query := fmt.Sprintf("SELECT SCHEMA_NAME FROM information_schema.schemata WHERE SCHEMA_NAME = %s;", quoteLiteral(branchDB))
	rows, err := p.Executor.QueryStrings(ctx, query)
	if err != nil {
		return nil, fmt.Errorf("%s: failed checking status for overlay %s: %w", ProviderName, branchDB, err)
	}
	for _, row := range rows {
		if row == branchDB {
			return &pkgdb.DatabaseStatus{
				Provisioned: true,
				SchemaName:  branchDB,
				Message:     fmt.Sprintf("Doris overlay database %s is provisioned", branchDB),
			}, nil
		}
	}
	return &pkgdb.DatabaseStatus{
		Provisioned: false,
		SchemaName:  branchDB,
		Message:     fmt.Sprintf("Doris overlay database %s not found", branchDB),
	}, nil
}
