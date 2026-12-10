//go:build integration

package migrate_test

import (
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/orpheus-agents/orpheus/internal/migrate"
	"github.com/orpheus-agents/orpheus/internal/testutil"
)

func TestCompactionMigrationsPreserveEventsOnDowngrade(t *testing.T) {
	ctx := t.Context()
	pool := testutil.DatabaseAt(t, 35)
	db := stdlib.OpenDB(*pool.Config().ConnConfig)
	defer func() { _ = db.Close() }()
	m, err := migrate.Provider(db, "../../migrations")
	if err != nil {
		t.Fatal(err)
	}
	for i := range 2 {
		if _, err := m.UpTo(ctx, 38); err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			if _, err := m.DownTo(ctx, 35); err != nil {
				t.Fatal(err)
			}
		}
	}
	sid := uuid.New()
	if _, err := pool.Exec(ctx, "INSERT INTO sessions(id,configuration) VALUES($1,'{}')", sid); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, "INSERT INTO session_events(session_id, sequence, type, data) VALUES($1, 1, 'compaction.updated', '{}')", sid); err != nil {
		t.Fatal(err)
	}
	_, err = m.Down(ctx)
	if e, ok := errors.AsType[*pgconn.PgError](err); !ok || e.Code != "23514" {
		t.Fatalf("downgrade: %v", err)
	}
	version, err := m.GetDBVersion(ctx)
	if err != nil || version != 38 {
		t.Fatalf("version=%d, error=%v", version, err)
	}
	var intact bool
	err = pool.QueryRow(ctx, `SELECT EXISTS(SELECT FROM session_events WHERE session_id=$1 AND type='compaction.updated')
		AND to_regclass('events_compaction_id') IS NOT NULL
		AND NOT EXISTS(SELECT FROM pg_constraint WHERE conrelid='session_events'::regclass AND conname='session_events_type_check')`, sid).Scan(&intact)
	if err != nil || !intact {
		t.Fatalf("incomplete rollback: %v, %v", intact, err)
	}
}
