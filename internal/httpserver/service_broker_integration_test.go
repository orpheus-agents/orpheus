//go:build integration

package httpserver

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/orpheus-agents/orpheus/internal/api"
	"github.com/orpheus-agents/orpheus/internal/broker"
	"github.com/orpheus-agents/orpheus/internal/broker/token"
	"github.com/orpheus-agents/orpheus/internal/config"
	"github.com/orpheus-agents/orpheus/internal/secret"
	"github.com/orpheus-agents/orpheus/internal/session"
	"github.com/orpheus-agents/orpheus/internal/store/db"
)

type brokerTransition struct {
	db.DBTX
	afterRead func()
}

type brokerRow struct {
	pgx.Row
	afterRead func()
}

func (r brokerRow) Scan(dest ...any) error {
	err := r.Row.Scan(dest...)
	r.afterRead()
	return err
}

func (q *brokerTransition) QueryRow(ctx context.Context, query string, args ...any) pgx.Row {
	row := q.DBTX.QueryRow(ctx, query, args...)
	if q.afterRead == nil {
		return row
	}
	fn := q.afterRead
	q.afterRead = nil
	return brokerRow{row, fn}
}

func TestLiveServiceResolution(t *testing.T) {
	server, s := testServer(t)
	ctx := t.Context()
	got := make(chan string, 10)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { got <- r.Header.Get("X-New-Key"); w.WriteHeader(204) }))
	defer upstream.Close()
	old := uuid.New()
	s.Deployment = config.Deployment{
		ServiceCodeByID: map[uuid.UUID]string{old: "demo"},
		FileSources:     map[string]map[string]string{"demo": {"key": "FILE_KEY"}},
		Services:        map[string]config.Service{"demo": {ID: old, Delivery: "broker", Endpoint: upstream.URL, Broker: &config.BrokerConfig{Auth: "header", Header: new("X-New-Key")}, Credentials: map[string]string{"key": "TOKEN"}}},
	}
	t.Setenv("FILE_KEY", "file-secret")
	s.BrokerCipher, _ = secret.New(base64.URLEncoding.EncodeToString(bytes.Repeat([]byte{1}, 32)))
	key, err := token.ParseKey(base64.URLEncoding.EncodeToString(bytes.Repeat([]byte{2}, 32)))
	if err != nil {
		t.Fatal(err)
	}
	queries := &brokerTransition{DBTX: s.Pool}
	h := broker.New(s.Deployment, key, db.New(queries), s.BrokerCipher)
	defer h.Wait()
	a := decodeHTTP[session.Acceptance](t, externalRequest(t, server, "POST", "/api/v1/sessions", strings.Replace(validBody, `"sandbox":{`, `"sandbox":{"services":["demo"],`, 1), uuid.NewString(), 202))
	if _, err := s.Pool.Exec(ctx, "UPDATE sessions SET sandbox_state='ready' WHERE id=$1", a.SessionID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Pool.Exec(ctx, "UPDATE runs SET status='running',execution_started_at=now(), deadline_at=now()+interval '1 minute',phase='agent' WHERE id=$1", a.RunID); err != nil {
		t.Fatal(err)
	}
	check := func(id uuid.UUID, header string, status int, want string) {
		t.Helper()
		r := httptest.NewRequest("GET", "/health?q=new-secret", nil)
		r.Header.Set(header, key.Sign(a.SessionID, id))
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		h.Wait()
		if w.Code != status {
			t.Fatalf("status %d, want %d", w.Code, status)
		}
		if want != "" {
			if len(got) != 1 || <-got != want {
				t.Fatal("wrong upstream credential")
			}
		} else if len(got) > 0 {
			t.Fatal("unexpected forwarding")
		}
	}
	check(old, "X-New-Key", 204, "file-secret")
	const path = "/api/v1/services"
	body := fmt.Sprintf(`{"code":"demo","name":"Demo","description":"Example","endpoint":%q,"delivery":"broker","broker":{"auth":"header","header":"X-New-Key"},"environment":{"URL":{"from":"endpoint"}},"credentials":{"key":"TOKEN"},"secrets":{"key":"db-secret"}}`, upstream.URL)
	assertServiceProblem(t, externalRequest(t, server, "POST", path, strings.Replace(body, "db-secret", `bad\nvalue`, 1), "", 422), "validation_error", []any{"body", "secrets", "key"})
	externalRequest(t, server, "POST", path, strings.Replace(body, `"TOKEN"`, `"URL"`, 1), "", 422)
	// Between the first database read and forwarding, replace the file
	// service and open access. The old token was never valid in this window.
	ready := func(state string) {
		t.Helper()
		if _, err := s.Pool.Exec(ctx, "UPDATE sessions SET sandbox_state=$2 WHERE id=$1", a.SessionID, state); err != nil {
			t.Fatal(err)
		}
	}
	ready("paused")
	var service api.ServiceDetails
	queries.afterRead = func() {
		service = decodeHTTP[api.ServiceDetails](t, externalRequest(t, server, "POST", path, body, "", 201))
		ready("ready")
	}
	check(old, "X-New-Key", 403, "")
	uri := path + "/" + service.ID.String()
	check(old, "X-New-Key", 403, "")
	assertServiceProblem(t, externalRequest(t, server, "PATCH", uri, `{"broker":{"auth":"bearer"},"secrets":{"key":"invalid,key"}}`, "", 422), "validation_error", []any{"body", "secrets", "key"})
	check(service.ID, "X-Wrong", 401, "")
	externalRequest(t, server, "PATCH", uri, `{"secrets":{"key":"invalid\r\nvalue"}}`, "", 422)
	check(service.ID, "X-New-Key", 204, "db-secret")
	externalRequest(t, server, "PATCH", uri, `{"secrets":{"key":"two words"}}`, "", 200)
	externalRequest(t, server, "PATCH", uri, `{"broker":{"auth":"bearer"}}`, "", 422)
	externalRequest(t, server, "PATCH", uri, `{"secrets":{"key":"new-secret"}}`, "", 200)
	check(service.ID, "X-New-Key", 204, "new-secret")
	if _, err := s.Pool.Exec(ctx, "UPDATE secrets SET ciphertext=repeat('a',16)::bytea WHERE id=(SELECT secret_id FROM services WHERE id=$1)", service.ID); err != nil {
		t.Fatal(err)
	}
	check(service.ID, "X-New-Key", 503, "")
	history, err := s.BrokerRequests(ctx, a.SessionID, a.RunID, &service.ID, false, false, 20, "")
	if err != nil || len(history.Items) != 3 || history.Items[0].RequestTarget != nil || history.Items[1].RequestTarget == nil || strings.Contains(*history.Items[1].RequestTarget, "new-secret") {
		t.Fatal("invalid audit trail", err)
	}
	externalRequest(t, server, "DELETE", uri, "", "", 204)
	check(service.ID, "X-New-Key", 403, "")
	check(old, "X-New-Key", 204, "file-secret")
}
