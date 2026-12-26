package dorisoverlay

import (
	"os"
	"strings"

	pkgdb "github.com/divergedev/diverge/pkg/database"
	"github.com/divergedev/diverge/pkg/registry"
)

func init() {
	pkgdb.Providers.Register(ProviderName, registry.Provider[pkgdb.DatabaseProvider]{
		Create: func(_ registry.Deps) (pkgdb.DatabaseProvider, error) {
			var tables []string
			if raw := os.Getenv("DIVERGE_DORIS_SEED_TABLES"); raw != "" {
				for _, part := range strings.Split(raw, ",") {
					if trimmed := strings.TrimSpace(part); trimmed != "" {
						tables = append(tables, trimmed)
					}
				}
			}
			return &Provider{
				SourceDatabase: os.Getenv("DIVERGE_DORIS_SOURCE_DB"),
				SeedTables:     tables,
				Host:           os.Getenv("DIVERGE_DORIS_HOST"),
				Port:           os.Getenv("DIVERGE_DORIS_PORT"),
			}, nil
		},
		Description: "Apache Doris zero-copy read-only overlay database backed by views over a synthetic *_seed database",
	})
}
