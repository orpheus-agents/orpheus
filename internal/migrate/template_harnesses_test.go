//go:build integration

package migrate_test

import (
	"slices"
	"testing"

	"github.com/jackc/pgx/v5/stdlib"
	"github.com/orpheus-agents/orpheus/internal/migrate"
	"github.com/orpheus-agents/orpheus/internal/testutil"
)

func TestTemplateHarnessesMigration(t *testing.T) {
	ctx := t.Context()
	pool := testutil.DatabaseAt(t, 46)
	db := stdlib.OpenDB(*pool.Config().ConnConfig)
	defer func() { _ = db.Close() }()
	m, err := migrate.Provider(db, "../../migrations")
	if err != nil {
		t.Fatal(err)
	}
	expected := map[string][]string{
		"Foo-CoDeX-medium": {"codex"}, "team/OpenCODE": {"opencode"},
		"opencode-CODEX": {"codex", "opencode"}, "neutral": {"codex", "opencode"},
	}
	for name := range expected {
		if _, err := pool.Exec(ctx, `INSERT INTO templates (id,template_name,tag,agentbox_template_id,active) VALUES(gen_random_uuid(),$1,'codex',$1,false)`, name); err != nil {
			t.Fatal(err)
		}
	}
	for range 2 {
		for _, version := range []int64{49, 50, 51} {
			if _, err := m.UpTo(ctx, version); err != nil {
				t.Fatal(err)
			}
			var validated, required bool
			if err := pool.QueryRow(ctx, `SELECT c.convalidated,a.attnotnull
 FROM pg_constraint c JOIN pg_attribute a ON c.conrelid=a.attrelid
 WHERE c.conrelid='templates'::regclass AND c.conname='templates_harnesses_check' AND a.attname='harnesses'`).Scan(&validated, &required); err != nil || validated != (version >= 50) || required != (version >= 51) {
				t.Fatal(version, validated, required, err)
			}
		}
		for name, want := range expected {
			var got []string
			if err := pool.QueryRow(ctx, `SELECT harnesses FROM templates WHERE template_name=$1 AND NOT active`, name).Scan(&got); err != nil || !slices.Equal(got, want) {
				t.Fatal(name, got, err)
			}
		}
		for _, invalid := range []string{"NULL", "'{}'", "'{other}'", "'{codex,NULL}'", "'{opencode,opencode}'", "'{{codex,opencode}}'"} {
			if _, err := pool.Exec(ctx, "UPDATE templates SET harnesses="+invalid); err == nil {
				t.Fatal("accepted", invalid)
			}
		}
		if _, err := pool.Exec(ctx, `UPDATE templates SET harnesses=ARRAY['opencode','codex']`); err != nil {
			t.Fatal(err)
		}
		if _, err := m.DownTo(ctx, 46); err != nil {
			t.Fatal(err)
		}
	}
}
