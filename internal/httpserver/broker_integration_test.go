//go:build integration

package httpserver

import (
	"errors"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/orpheus-agents/orpheus/internal/api"
	"github.com/orpheus-agents/orpheus/internal/session"
	"github.com/orpheus-agents/orpheus/internal/store/db"
)

func TestBrokerRequestHistory(t *testing.T) {
	server, s := testServer(t)
	a := decodeHTTP[session.Acceptance](t, externalRequest(t, server, "POST", "/api/v1/sessions", validBody, uuid.NewString(), 202))
	path := "/api/v1/sessions/" + a.SessionID.String() + "/runs/" + a.RunID.String() + "/broker-requests"
	get := func(q string) api.BrokerRequestPage {
		return decodeHTTP[api.BrokerRequestPage](t, externalRequest(t, server, "GET", path+q, "", "", 200))
	}
	if p := get(""); p.Items == nil || len(p.Items) != 0 || p.NextCursor != nil {
		t.Fatal(p)
	}
	current, err := s.SaveService(t.Context(), nil, []byte(`{"code":"current","name":"Test","description":"Test service","delivery":"direct","endpoint":"https://example.test","environment":{"HOST":{"from":"endpoint"}}}`))
	if err != nil {
		t.Fatal(err)
	}
	id, gone := current.ID, uuid.New()
	for _, v := range []struct {
		id      uuid.UUID
		status  int16
		outcome string
	}{{id, 200, "upstream"}, {gone, 403, "denied"}, {id, 404, "upstream"}} {
		_, err := db.New(s.Pool).RecordBrokerRequest(t.Context(), db.RecordBrokerRequestParams{RunID: a.RunID, ServiceID: v.id, StartedAt: time.Now(), HttpStatus: &v.status, Method: "GET", Phase: "agent", Outcome: v.outcome})
		if err != nil {
			t.Fatal(err)
		}
	}
	p := get("?limit=1")
	if len(p.Items) != 1 || p.NextCursor == nil || p.Items[0].ServiceCode == nil || *p.Items[0].ServiceCode != "current" || *p.Items[0].HTTPStatus != 404 {
		t.Fatal(p)
	}
	cursor := "?cursor=" + url.QueryEscape(*p.NextCursor)
	p = get(cursor + "&order=desc")
	if len(p.Items) != 2 || p.Items[0].ServiceCode != nil || p.Items[0].ServiceID != gone || p.NextCursor != nil {
		t.Fatal(p)
	}
	if len(get("?errors_only=true").Items) != 2 || len(get("?service_id="+gone.String()).Items) != 1 {
		t.Fatal("filters")
	}
	asc := get("?order=asc&limit=2")
	if len(asc.Items) != 2 || *asc.Items[0].HTTPStatus != 200 || *asc.Items[1].HTTPStatus != 403 || asc.NextCursor == nil {
		t.Fatal(asc)
	}
	next := "?cursor=" + url.QueryEscape(*asc.NextCursor)
	if last := get(next + "&order=asc"); len(last.Items) != 1 || *last.Items[0].HTTPStatus != 404 || last.NextCursor != nil {
		t.Fatal(last)
	}
	if filtered := get("?order=asc&errors_only=true&service_id=" + id.String()); len(filtered.Items) != 1 || *filtered.Items[0].HTTPStatus != 404 {
		t.Fatal(filtered)
	}
	externalRequest(t, server, "GET", path+cursor+"&order=asc", "", "", 400)
	externalRequest(t, server, "GET", path+next, "", "", 400)
	externalRequest(t, server, "GET", path+next+"&order=asc&errors_only=true", "", "", 400)
	externalRequest(t, server, "GET", path+"?order=invalid", "", "", 422)
	externalRequest(t, server, "GET", path+cursor+"&errors_only=true", "", "", 400)
	externalRequest(t, server, "GET", strings.Replace(path, a.SessionID.String(), uuid.NewString(), 1), "", "", 404)
}

func TestBrokerRequestHistoryLateCommit(t *testing.T) {
	server, s := testServer(t)
	a := decodeHTTP[session.Acceptance](t, externalRequest(t, server, "POST", "/api/v1/sessions", validBody, uuid.NewString(), 202))
	path := "/api/v1/sessions/" + a.SessionID.String() + "/runs/" + a.RunID.String() + "/broker-requests?order=asc"
	get := func(q string) api.BrokerRequestPage {
		return decodeHTTP[api.BrokerRequestPage](t, externalRequest(t, server, "GET", path+q, "", "", 200))
	}
	ctx := t.Context()
	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	record := func(q *db.Queries, status int16) {
		t.Helper()
		_, err := q.RecordBrokerRequest(ctx, db.RecordBrokerRequestParams{
			RunID: a.RunID, ServiceID: uuid.New(), StartedAt: time.Now(), HttpStatus: &status,
			Method: "GET", Phase: "agent", Outcome: "upstream",
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	record(db.New(tx), 200)
	record(db.New(s.Pool), 201)
	record(db.New(s.Pool), 202)
	first := get("&limit=1")
	if len(first.Items) != 1 || *first.Items[0].HTTPStatus != 201 || first.NextCursor == nil {
		t.Fatal(first)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	next := get("&cursor=" + url.QueryEscape(*first.NextCursor))
	if len(next.Items) != 1 || *next.Items[0].HTTPStatus != 202 {
		t.Fatal(next)
	}
	refreshed := get("")
	if len(refreshed.Items) != 3 || *refreshed.Items[0].HTTPStatus != 200 ||
		refreshed.Items[1].ID != first.Items[0].ID || refreshed.Items[2].ID != next.Items[0].ID {
		t.Fatal(refreshed)
	}
}

func TestBrokerAccess(t *testing.T) {
	server, s := testServer(t)
	a := decodeHTTP[session.Acceptance](t, externalRequest(t, server, "POST", "/api/v1/sessions", validBody, uuid.NewString(), 202))
	ctx := t.Context()
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := s.Pool.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	run := func(set string) { t.Helper(); exec("UPDATE runs SET "+set+" WHERE id=$1", a.RunID) }
	ids := map[string]uuid.UUID{"base": uuid.New(), "extra": uuid.New()}
	for code, id := range ids {
		exec(`INSERT INTO services(id,code,name,description,endpoint,delivery,broker,environment,credentials) VALUES ($1,$2,'test','test','https://example.test','broker','{"auth":"bearer"}','{"URL":{"from":"endpoint"}}','{}')`, id, code)
	}
	check := func(code string, allowed bool, phase string) time.Time {
		t.Helper()
		got, err := db.New(s.Pool).BrokerAccess(ctx, db.BrokerAccessParams{SessionID: a.SessionID, ServiceID: ids[code]})
		if err != nil || got.RunID != a.RunID || time.Now().Before(got.AccessUntil) != allowed || got.Phase != phase {
			t.Fatalf("%s: got %+v %v", code, got, err)
		}
		return got.AccessUntil
	}
	exec(`INSERT INTO session_services(session_id,service_code) VALUES($1,'base')`, a.SessionID)
	exec(`INSERT INTO run_services(run_id,service_code) VALUES($1,'extra')`, a.RunID)
	check("base", false, "preparation")
	exec("UPDATE sessions SET sandbox_state='ready' WHERE id=$1", a.SessionID)
	run("status='starting',phase='after_create'")
	exec(`INSERT INTO hook_executions(id,session_id,run_id,name,status,deadline_at) VALUES($1,$2,$3,'after_create','running',now()+interval '1 minute')`, uuid.New(), a.SessionID, a.RunID)
	check("base", true, "after_create")
	check("extra", false, "after_create")
	run("phase='before_run'")
	exec("UPDATE hook_executions SET name='before_run' WHERE run_id=$1", a.RunID)
	check("extra", true, "before_run")
	exec("UPDATE hook_executions SET deadline_at=now() WHERE run_id=$1", a.RunID)
	check("extra", false, "before_run")
	exec("UPDATE hook_executions SET status='completed' WHERE run_id=$1", a.RunID)
	check("base", false, "preparation")
	exec(`INSERT INTO operations(id,session_id,run_id,kind,status,attempted_at) VALUES($1,$2,$3,'launch','sending',now())`, uuid.New(), a.SessionID, a.RunID)
	deadline := check("base", true, "preparation")
	for _, status := range []string{"uncertain", "confirmed"} {
		exec("UPDATE operations SET status=$2 WHERE run_id=$1 AND kind='launch'", a.RunID, status)
		if !check("base", true, "preparation").Equal(deadline) {
			t.Fatalf("%s changed the launch deadline", status)
		}
		check("extra", false, "preparation")
	}
	exec("UPDATE operations SET status='uncertain' WHERE run_id=$1 AND kind='launch'", a.RunID)
	exec("UPDATE operations SET attempted_at=now()-interval '6 minutes' WHERE run_id=$1", a.RunID)
	check("base", false, "preparation")
	run("execution_started_at=now(), deadline_at=now()+interval '1 minute',phase='agent'")
	check("base", true, "agent")
	check("extra", false, "agent")
	run("status='running',deadline_at=now()")
	check("base", false, "agent")
	run("cancel_requested_at=now(),deadline_at=now()+interval '1 minute'")
	check("base", false, "agent")
	run("agent_status='cancelled',status='finalizing',phase='after_run'")
	exec("UPDATE hook_executions SET name='after_run',status='running',deadline_at=now()+interval '1 minute' WHERE run_id=$1", a.RunID)
	check("extra", true, "after_run")
	exec("UPDATE sessions SET sandbox_state='paused' WHERE id=$1", a.SessionID)
	check("base", false, "after_run")
	run("status='cancelled'")
	if _, err := db.New(s.Pool).BrokerAccess(ctx, db.BrokerAccessParams{SessionID: a.SessionID, ServiceID: ids["base"]}); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatal(err)
	}
}
