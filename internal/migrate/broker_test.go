//go:build integration

package migrate_test

import (
	"testing"

	"github.com/jackc/pgx/v5/stdlib"
	"github.com/orpheus-agents/orpheus/internal/migrate"
	"github.com/orpheus-agents/orpheus/internal/testutil"
)

func TestBrokerMigration(t *testing.T) {
	pool := testutil.DatabaseAt(t, 40)
	database := stdlib.OpenDB(*pool.Config().ConnConfig)
	defer func() { _ = database.Close() }()
	provider, err := migrate.Provider(database, "../../migrations")
	if err != nil {
		t.Fatal(err)
	}
	for _, up := range []bool{true, false, true} {
		if up {
			_, err = provider.UpTo(t.Context(), 41)
		} else {
			_, err = provider.DownTo(t.Context(), 40)
		}
		if err != nil {
			t.Fatal(err)
		}
		var ok bool
		if err = pool.QueryRow(t.Context(), "SELECT to_regclass('broker_requests') IS NOT NULL").Scan(&ok); err != nil || ok != up {
			t.Fatal(ok, err)
		}
	}
}
