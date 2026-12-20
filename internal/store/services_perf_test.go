//go:build integration && perf

package store

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/orpheus-agents/orpheus/internal/store/db"
	"github.com/orpheus-agents/orpheus/internal/testutil"
)

// Inspect the actual sqlc statements. Writes run only under EXPLAIN in a
// rollback-only transaction, so DELETE is never measured against empty rows.
type servicePlans struct {
	db.DBTX
	t *testing.T
}

func (p servicePlans) check(ctx context.Context, query string, args ...any) {
	p.t.Helper()
	var plan string
	if err := p.DBTX.QueryRow(ctx, "EXPLAIN (ANALYZE, BUFFERS, FORMAT JSON) "+query, args...).Scan(&plan); err != nil {
		p.t.Fatal(err)
	}
	var result []struct {
		Plan     map[string]any
		Time     float64 `json:"Execution Time"`
		Triggers json.RawMessage
	}
	if err := json.Unmarshal([]byte(plan), &result); err != nil {
		p.t.Fatal(err)
	}
	var inspect func(map[string]any)
	inspect = func(node map[string]any) {
		if node["Node Type"] == "Seq Scan" && node["Relation Name"] != "services" && node["Relation Name"] != "hook_executions" {
			p.t.Fatalf("archive scan: %s", plan)
		}
		children, _ := node["Plans"].([]any)
		for _, child := range children {
			inspect(child.(map[string]any))
		}
	}
	if !strings.Contains(query, "DELETE FROM") {
		inspect(result[0].Plan)
	}
	p.t.Logf("%s %.2f ms %s", strings.Split(query, "\n")[0], result[0].Time, result[0].Triggers)
}
func (p servicePlans) Query(ctx context.Context, q string, args ...any) (pgx.Rows, error) {
	p.check(ctx, q, args...)
	return p.DBTX.Query(ctx, q, args...)
}
func (p servicePlans) QueryRow(ctx context.Context, q string, args ...any) pgx.Row {
	p.check(ctx, q, args...)
	return p.DBTX.QueryRow(ctx, q, args...)
}
func (p servicePlans) Exec(ctx context.Context, q string, args ...any) (pgconn.CommandTag, error) {
	p.check(ctx, q, args...)
	return pgconn.NewCommandTag("DELETE 1"), nil
}

func TestServiceLargeArchive(t *testing.T) {
	ctx := t.Context()
	pool := testutil.DatabaseAt(t, 41)
	cfg := *pool.Config().ConnConfig
	cfg.Tracer = nil
	cfg.RuntimeParams["statement_timeout"] = "0"
	database := stdlib.OpenDB(cfg)
	defer func() { _ = database.Close() }()
	seed := func(queries ...string) {
		t.Helper()
		for _, q := range queries {
			if _, err := database.ExecContext(ctx, q); err != nil {
				t.Fatal(err)
			}
		}
	}
	seed(
		`INSERT INTO secrets(id,nonce,ciphertext) SELECT md5('k'||i)::uuid,repeat('a',12)::bytea,repeat('b',16)::bytea FROM generate_series(1,110002) i`,
		`INSERT INTO sessions(id,configuration,env_secret_id,sandbox_state) SELECT md5('s'||i)::uuid,jsonb_build_object('public',jsonb_build_object('sandbox',jsonb_build_object('services',CASE WHEN i%5=0 THEN '[]' ELSE '["base","old"]' END::jsonb))),CASE WHEN i<=10000 THEN md5('k'||i)::uuid END,'ready' FROM generate_series(1,100000) i`,
		`INSERT INTO runs(id,session_id,number,status,execution_started_at,deadline_at,env_secret_id,services)
 SELECT md5('r'||i||':'||n)::uuid,md5('s'||i)::uuid,n,CASE WHEN n=10 AND i=1 THEN 'running' ELSE 'completed' END,now(),now()+interval '30 minutes',CASE WHEN n=1 THEN md5('k'||(10000+i))::uuid END,CASE WHEN i%5=0 THEN '[]' ELSE '["hook"]' END::jsonb FROM generate_series(1,100000) i CROSS JOIN generate_series(1,10)n`,
		`INSERT INTO session_events(session_id,sequence,type,data) SELECT session_id,number,'run.updated',jsonb_build_object('id',id,'services',services,'status',status,'hooks','[]'::jsonb,'env_names','[]'::jsonb,'input_fingerprint',repeat(md5(id::text),5)) FROM runs`)
	start := time.Now()
	testutil.MigrateTo(t, database, 45)
	t.Log("upgrade", time.Since(start))
	seed(
		`INSERT INTO services(id,code,name,description,endpoint,delivery,credentials,environment,secret_id) SELECT md5(c)::uuid,c,c,c,'https://example.test','direct','{"key":"TOKEN"}','{"URL":{"from":"endpoint"}}',md5('k'||i)::uuid FROM (VALUES('base',110001),('hook',110002)) v(c,i)`,
		`UPDATE session_services SET service_id=md5('base')::uuid WHERE service_code='base'`,
		`UPDATE run_services SET service_id=md5('hook')::uuid WHERE run_id IN (SELECT id FROM runs WHERE number=1 LIMIT 100)`,
		`INSERT INTO broker_requests(run_id,service_id,started_at,duration_ms,outcome,phase,method) SELECT id,md5('base')::uuid,now(),1,'upstream','agent','GET' FROM runs WHERE number=1`,
		`INSERT INTO broker_requests(run_id,service_id,started_at,duration_ms,outcome,phase,method) SELECT md5('r1:10')::uuid,md5('base')::uuid,now(),1,'upstream','agent','GET' FROM generate_series(1,1000)`,
		"ANALYZE session_services", "ANALYZE run_services", "ANALYZE sessions", "ANALYZE runs", "ANALYZE broker_requests", "ANALYZE secrets")
	// A statement timeout while clearing links must leave the entire service intact.
	timeout, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = timeout.Rollback(ctx) }()
	if _, err := timeout.Exec(ctx, "SET LOCAL statement_timeout='1ms'"); err != nil {
		t.Fatal(err)
	}
	_, err = timeout.Exec(ctx, "DELETE FROM services WHERE code='base'")
	if fail, ok := errors.AsType[*pgconn.PgError](err); !ok || fail.Code != "57014" {
		t.Fatal("expected statement timeout", err)
	}
	if err := timeout.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := pool.QueryRow(ctx, "SELECT count(*) FROM services s JOIN secrets k ON s.secret_id=k.id JOIN session_services r ON r.service_id=s.id WHERE s.code='base'").Scan(&count); err != nil || count != 80000 {
		t.Fatal(count, err)
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	plans := servicePlans{tx, t}
	q := db.New(plans)
	var sid, rid, base, hook uuid.UUID
	if err := tx.QueryRow(ctx, "SELECT md5('s1')::uuid,md5('r1:10')::uuid,md5('base')::uuid,md5('hook')::uuid").Scan(&sid, &rid, &base, &hook); err != nil {
		t.Fatal(err)
	}
	for _, n := range []int{1, 200} {
		var ids []uuid.UUID
		if err := tx.QueryRow(ctx, "SELECT array_agg(md5('s'||i)::uuid) FROM generate_series(1,$1::integer)i", n).Scan(&ids); err != nil {
			t.Fatal(err)
		}
		if _, err := q.SessionServices(ctx, ids); err != nil {
			t.Fatal(err)
		}
		if err := tx.QueryRow(ctx, "SELECT array_agg(md5('r'||i||':10')::uuid) FROM generate_series(1,$1::integer)i", n).Scan(&ids); err != nil {
			t.Fatal(err)
		}
		if _, err := q.RunServices(ctx, ids); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := q.EnvironmentServices(ctx, []string{"base", "hook", "old"}); err != nil {
		t.Fatal(err)
	}
	if _, err := q.ServiceCodes(ctx, []uuid.UUID{base, hook}); err != nil {
		t.Fatal(err)
	}
	for _, filter := range []*uuid.UUID{nil, &base} {
		params := db.ListBrokerRequestsParams{RunID: rid, ServiceID: filter, PageSize: 51}
		if _, err := q.ListBrokerRequests(ctx, params); err != nil {
			t.Fatal(err)
		}
		if _, err := q.ListBrokerRequestsAsc(ctx, db.ListBrokerRequestsAscParams(params)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := tx.Exec(ctx, `UPDATE services SET delivery='broker',broker='{"auth":"bearer"}'`); err != nil {
		t.Fatal(err)
	}
	access := func(id uuid.UUID, allowed bool) {
		row, err := q.BrokerAccess(ctx, db.BrokerAccessParams{SessionID: sid, ServiceID: id})
		if err != nil || time.Now().Before(row.AccessUntil) != allowed {
			t.Fatal(id, err)
		}
	}
	access(base, true)
	access(hook, false)
	if _, err := tx.Exec(ctx, "UPDATE runs SET phase='before_run' WHERE id=$1", rid); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, "INSERT INTO hook_executions(id,session_id,run_id,name,status,deadline_at) VALUES($1,$2,$3,'before_run','running',now()+interval '1 minute')", uuid.New(), sid, rid); err != nil {
		t.Fatal(err)
	}
	access(hook, true)
	for _, id := range []uuid.UUID{hook, base} {
		var key uuid.UUID
		if err := tx.QueryRow(ctx, "SELECT secret_id FROM services WHERE id=$1", id).Scan(&key); err != nil {
			t.Fatal(err)
		}
		for _, table := range []string{"sessions", "runs"} {
			plans.check(ctx, "SELECT id FROM "+table+" WHERE env_secret_id=$1", key)
			plans.check(ctx, "SELECT service_code FROM "+strings.TrimSuffix(table, "s")+"_services WHERE service_id=$1", id)
		}
		if _, err := q.DeleteService(ctx, id); err != nil {
			t.Fatal(err)
		}
		if _, err := q.DeleteSecret(ctx, key); err != nil {
			t.Fatal(err)
		}
	}
}
