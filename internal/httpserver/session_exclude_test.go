//go:build integration

package httpserver

import (
	"net/url"
	"reflect"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/orpheus-agents/orpheus/internal/session"
)

func TestSessionExclusions(t *testing.T) {
	server, s := testServer(t)
	const path = "/api/v1/sessions"
	create := func() session.Acceptance {
		return decodeHTTP[session.Acceptance](t, externalRequest(t, server, "POST", path, externalBody, uuid.NewString(), 202))
	}
	first := create()
	second := create()
	mid := uuid.New()
	if _, err := s.Pool.Exec(t.Context(), `INSERT INTO messages(id,session_id,run_id,role,kind,text,registered_sequence)
		VALUES($1,$2,$3,'assistant','answer','final answer',100)`, mid, first.SessionID, first.RunID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Pool.Exec(t.Context(), "UPDATE runs SET status='completed', final_message_id=$1 WHERE id=$2", mid, first.RunID); err != nil {
		t.Fatal(err)
	}
	get := func(query string) []byte {
		return externalRequest(t, server, "GET", path+query, "", "", 200)
	}
	type item = map[string]any
	type page = session.Page[item]
	details := []item{
		decodeHTTP[item](t, get("/"+first.SessionID.String())),
		decodeHTTP[item](t, get("/"+second.SessionID.String())),
	}
	if details[0]["final_message"] == nil || details[1]["final_message"] != nil {
		t.Fatal("expected a message and a null")
	}
	full := get("?namespace=redmine")
	if got := decodeHTTP[page](t, full); !reflect.DeepEqual(got.Items, details) {
		t.Fatal("default list must match session details")
	}
	fields := []string{"configuration.agent.instructions", "configuration.hooks", "final_message"}
	for mask := range 1 << len(fields) {
		want := decodeHTTP[page](t, full)
		var excluded []string
		for i, field := range fields {
			if mask&(1<<i) == 0 {
				continue
			}
			excluded = append(excluded, field)
			for _, row := range want.Items {
				parts := strings.Split(field, ".")
				for _, name := range parts[:len(parts)-1] {
					row = row[name].(item)
				}
				delete(row, parts[len(parts)-1])
			}
		}
		query := "?namespace=redmine"
		if len(excluded) != 0 {
			query += "&exclude=" + strings.Join(excluded, ",")
		}
		if got := decodeHTTP[page](t, get(query)); !reflect.DeepEqual(got, want) {
			t.Fatalf("unexpected projection for %s: %#v", query, got)
		}
	}
	start := decodeHTTP[page](t, get("?limit=1&exclude=final_message"))
	if start.NextCursor == nil || len(start.Items) != 1 {
		t.Fatal("expected first page with cursor")
	}
	next := decodeHTTP[page](t, get("?limit=1&cursor="+url.QueryEscape(*start.NextCursor)))
	if len(next.Items) != 1 || !reflect.DeepEqual(next.Items[0], details[1]) || next.NextCursor != nil {
		t.Fatal("changing exclusions must preserve pagination")
	}
	if got := decodeHTTP[item](t, get("/"+first.SessionID.String())); !reflect.DeepEqual(got, details[0]) {
		t.Fatal("projection changed stored session")
	}
}

func TestSessionExclusionsInvalid(t *testing.T) {
	server, _ := testServer(t)
	externalRequest(t, server, "GET", "/api/v1/sessions?exclude=final_message;id", "", "", 422)
	for _, query := range []string{"exclude", "exclude=", "exclude=id", "exclude=configuration", "exclude=final_message,unknown",
		"exclude=final_message,", "exclude=final_message,final_message", "exclude=final_message&exclude=configuration.hooks"} {
		t.Run(query, func(t *testing.T) {
			raw := externalRequest(t, server, "GET", "/api/v1/sessions?"+query, "", "", 422)
			problem := decodeHTTP[struct{ Error session.Error }](t, raw)
			if problem.Error.Code != "validation_error" || len(problem.Error.Details) == 0 || len(problem.Error.Details[0].Path) < 2 || !reflect.DeepEqual(problem.Error.Details[0].Path[:2], []any{"query", "exclude"}) {
				t.Fatal(string(raw))
			}
		})
	}
}
