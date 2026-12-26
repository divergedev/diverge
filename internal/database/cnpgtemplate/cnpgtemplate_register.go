package cnpgtemplate

import (
	"os"

	pkgdb "github.com/divergedev/diverge/pkg/database"
	"github.com/divergedev/diverge/pkg/registry"
)

func init() {
	pkgdb.Providers.Register(ProviderName, registry.Provider[pkgdb.DatabaseProvider]{
		Create: func(_ registry.Deps) (pkgdb.DatabaseProvider, error) {
			return &Provider{
				SourceDatabase: os.Getenv("DIVERGE_CNPG_TEMPLATE_SOURCE_DB"),
				AdminDSN:       os.Getenv("DIVERGE_CNPG_TEMPLATE_ADMIN_DSN"),
				Host:           os.Getenv("DIVERGE_DB_HOST"),
				Port:           os.Getenv("DIVERGE_DB_PORT"),
				SSLMode:        os.Getenv("DIVERGE_DB_SSLMODE"),
			}, nil
		},
		Description: "PostgreSQL template-database ephemeral branch cloned from a synthetic *_seed database",
	})
}
