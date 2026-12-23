//go:build integration

package httpserver

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/orpheus-agents/orpheus/internal/api"
	"github.com/orpheus-agents/orpheus/internal/secret"

	"github.com/google/uuid"
	"github.com/orpheus-agents/orpheus/internal/config"
	"github.com/orpheus-agents/orpheus/internal/session"
)

func TestServiceRequests(t *testing.T) {
	server, s := testServer(t)
	externalRequest(t, server, "POST", "/api/v1/services", `{"code":"gitlab","name":"GitLab","description":"Repositories","delivery":"direct","endpoint":"https://gitlab.example","environment":{"GITLAB_HOST":{"from":"endpoint.host"}},"credentials":{"key":"GITLAB_TOKEN"},"secrets":{"key":"test-token"}}`, "", 201)
	for _, tc := range []struct {
		body string
		path []any
	}{
		{strings.Replace(validBody, `"messages":`, `"services":["missing"],"messages":`, 1), []any{"body", "services", float64(0)}},
		{strings.Replace(validBody, `"sandbox":{`, `"sandbox":{"services":["missing"],`, 1), []any{"body", "configuration", "sandbox", "services", float64(0)}},
	} {
		raw := externalRequest(t, server, "POST", "/api/v1/sessions", tc.body, uuid.NewString(), 422)
		assertServiceProblem(t, raw, "unknown_service", tc.path)
	}
	for _, value := range []string{`null`, `"gitlab"`, `["gitlab","gitlab"]`, `[""]`, `["BAD"]`, `["missing"]`} {
		for _, body := range []string{
			strings.Replace(validBody, `"messages":`, `"services":`+value+`,"messages":`, 1),
			strings.Replace(validBody, `"sandbox":{`, `"sandbox":{"services":`+value+`,`, 1),
		} {
			externalRequest(t, server, "POST", "/api/v1/sessions", body, uuid.NewString(), 422)
		}
	}
	var count int
	if err := s.Pool.QueryRow(t.Context(), "SELECT count(*) FROM sessions").Scan(&count); err != nil || count != 0 {
		t.Fatal("rejected admission persisted", count, err)
	}
	body := strings.Replace(validBody, `"sandbox":{`, `"sandbox":{"env":{"GITLAB_TOKEN":"literal"},"services":["gitlab"],`, 1)
	body = strings.Replace(body, `"messages":`, `"services":["gitlab"],"messages":`, 1)
	a := decodeHTTP[session.Acceptance](t, externalRequest(t, server, "POST", "/api/v1/sessions", body, uuid.NewString(), 202))
	base := "/api/v1/sessions/" + a.SessionID.String()
	raw := externalRequest(t, server, "POST", base+"/runs", `{"messages":[{"text":"next"}],"services":["missing"]}`, uuid.NewString(), 422)
	assertServiceProblem(t, raw, "unknown_service", []any{"body", "services", float64(0)})
	sess := decodeHTTP[session.Session](t, externalRequest(t, server, "GET", base, "", "", 200))
	if len(sess.Configuration.Sandbox.Services) != 1 || sess.Configuration.Sandbox.Services[0].Code != "gitlab" {
		t.Fatal(sess.Configuration)
	}
	run := decodeHTTP[session.Run](t, externalRequest(t, server, "GET", base+"/runs/"+a.RunID.String(), "", "", 200))
	if len(run.Services) != 1 || run.Services[0].Code != "gitlab" {
		t.Fatal(run)
	}
	for _, value := range []string{`null`, `["gitlab","gitlab"]`, `["missing"]`} {
		externalRequest(t, server, "POST", base+"/runs", `{"messages":[{"text":"next"}],"services":`+value+`}`, uuid.NewString(), 422)
	}
	externalRequest(t, server, "POST", base+"/runs/"+a.RunID.String()+"/messages", `{"messages":[{"text":"clarify"}],"services":[]}`, uuid.NewString(), 422)
	if _, err := s.Cancel(t.Context(), a.SessionID, a.RunID); err != nil {
		t.Fatal(err)
	}
	next := decodeHTTP[session.Acceptance](t, externalRequest(t, server, "POST", base+"/runs", `{"messages":[{"text":"next"}],"env":{"GITLAB_TOKEN":"literal"},"services":["gitlab"]}`, uuid.NewString(), 202))
	run = decodeHTTP[session.Run](t, externalRequest(t, server, "GET", base+"/runs/"+next.RunID.String(), "", "", 200))
	if len(run.Services) != 1 || run.Services[0].Code != "gitlab" {
		t.Fatal(run)
	}
}

func assertServiceProblem(t *testing.T, raw []byte, code string, path []any) {
	t.Helper()
	var body struct{ Error session.Error }
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatal(err)
	}
	if body.Error.Code != code || len(body.Error.Details) != 1 || !reflect.DeepEqual(body.Error.Details[0].Path, path) {
		t.Fatalf("expected %s at %v, got %s", code, path, raw)
	}
}

func TestServiceCatalogLifecycle(t *testing.T) {
	server, s := testServer(t)
	ctx := t.Context()
	const path = "/api/v1/services"
	const body = `{"code":"example","name":"Example","description":"Example service","delivery":"direct","endpoint":"https://new.example/path","environment":{"HOST":{"from":"endpoint.host"},"REGION":"eu"},"credentials":{"username":"USER_NAME","password":"PASSWORD"},"secrets":{"username":"test-user","password":"test-pass"}}`
	call := func(method, url, body string, status int) []byte {
		t.Helper()
		raw := externalRequest(t, server, method, url, body, "", status)
		for _, key := range []string{"test-user", "test-pass", "updated-value", "secret_id", `"secrets":`} {
			if strings.Contains(string(raw), key) {
				t.Fatal("credential data in response")
			}
		}
		return raw
	}
	t.Setenv("PASSWORD", "worker-value")
	assertCatalogJSON(t, call("GET", path, "", 200), `{"items":[],"next_cursor":null,"prev_cursor":null}`)
	raw := strings.Replace(validBody, `"sandbox":{`, `"sandbox":{"services":["example"],`, 1)
	raw = strings.Replace(raw, `"messages":`, `"services":["example"],"messages":`, 1)
	admit := func() session.Acceptance {
		return decodeHTTP[session.Acceptance](t, externalRequest(t, server, "POST", "/api/v1/sessions", raw, uuid.NewString(), 202))
	}
	externalRequest(t, server, "POST", "/api/v1/sessions", raw, uuid.NewString(), 422)
	get := func(a session.Acceptance, id *uuid.UUID) {
		t.Helper()
		sess, err := s.Session(ctx, a.SessionID)
		if err != nil {
			t.Fatal(err)
		}
		run, err := s.Run(ctx, a.SessionID, a.RunID)
		want := []session.ServiceRef{{Code: "example", ID: id}}
		if err != nil || !reflect.DeepEqual(run.Services, want) || !reflect.DeepEqual(sess.Configuration.Sandbox.Services, want) {
			t.Fatal("service references", err)
		}
	}
	assertServiceProblem(t, call("POST", path, strings.Replace(body, "PASSWORD", "HOST", 1), 422), "validation_error", []any{"body", "credentials", "password"})
	created := decodeHTTP[api.ServiceDetails](t, call("POST", path, body, 201))
	url := path + "/" + created.ID.String()
	call("POST", path, body, 409)
	call("GET", url, "", 200)
	assertServiceProblem(t, call("PATCH", url, `{"credentials":{"username":"USER_NAME","password":"REGION"}}`, 422), "validation_error", []any{"body", "credentials", "password"})
	call("PATCH", url, `{"credentials":{"username":"USER_NAME","password":"USER_NAME"}}`, 422)
	current := admit()
	get(current, &created.ID)
	for _, patch := range []string{`{}`, `{"code":"example"}`, `{"secrets":{}}`, `{"secrets":{"password":null}}`, `{"credentials":{"new":"NEW"}}`, `{"credentials":{"key":"BROKER_ENCRYPTION_KEY"}}`, `{"environment":{"HOME":"secret"}}`, `{"endpoint":"https://name:password@test.invalid"}`, `{"broker":{"auth":"basic"}}`} {
		call("PATCH", url, patch, 422)
	}
	env := func() map[string]string {
		t.Helper()
		out, err := s.ResolveEnvironment(ctx, current.RunID, config.EnvironmentInput{SessionID: current.SessionID}, config.EnvironmentInput{})
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	if e := env(); e["PASSWORD"] != "test-pass" || e["HOST"] != "new.example" || e["REGION"] != "eu" {
		t.Fatal("wrong direct settings")
	}
	if _, err := s.ResolveEnvironment(ctx, uuid.Nil, config.EnvironmentInput{SessionID: current.SessionID, EnvFrom: []string{"PASSWORD"}}, config.EnvironmentInput{}); err == nil {
		t.Fatal("credential assignment granted implicit env_from")
	}
	call("PATCH", url, `{"secrets":{"password":"updated-value"}}`, 200)
	const basic = `{"delivery":"broker","broker":{"auth":"basic"}}`
	call("PATCH", url, basic, 503)
	s.BrokerCipher, _ = secret.New(base64.URLEncoding.EncodeToString(bytes.Repeat([]byte{1}, 32)))
	call("PATCH", url, basic, 200)
	assertServiceProblem(t, call("PATCH", url, `{"secrets":{"password":"bad\npass"}}`, 422), "validation_error", []any{"body", "secrets", "password"})
	assertServiceProblem(t, call("PATCH", url, `{"secrets":{"username":"bad:login"}}`, 422), "validation_error", []any{"body", "secrets", "username"})
	call("PATCH", url, `{"delivery":"direct"}`, 422)
	call("PATCH", url, `{"delivery":"direct","broker":null,"credentials":{"username":"USER_NAME","password":"UPDATED"}}`, 200)
	if e := env(); e["UPDATED"] != "updated-value" || e["USER_NAME"] != "test-user" || e["PASSWORD"] != "" {
		t.Fatal("lost values across updates")
	}
	call("PATCH", url, `{"credentials":{}}`, 200)
	call("DELETE", url, "", 204)
	call("DELETE", url, "", 404)
	get(current, nil)
	if _, err := s.ResolveEnvironment(ctx, current.RunID, config.EnvironmentInput{SessionID: current.SessionID}, config.EnvironmentInput{}); err == nil {
		t.Fatal("deleted service resolved")
	}
	other := decodeHTTP[api.ServiceDetails](t, call("POST", path, body, 201))
	if other.ID == created.ID {
		t.Fatal("reused ID")
	}
	get(current, nil)
	if env()["PASSWORD"] != "test-pass" {
		t.Fatal("did not resolve recreated service by code")
	}
	call("DELETE", path+"/"+other.ID.String(), "", 204)
	var orphans int
	if err := s.Pool.QueryRow(ctx, "SELECT count(*) FROM secrets k WHERE NOT EXISTS (SELECT FROM llm_accounts WHERE api_key_secret_id=k.id)").Scan(&orphans); err != nil || orphans != 0 {
		t.Fatal(orphans, err)
	}
}

func TestServiceSearchEncoding(t *testing.T) {
	server, s := testServer(t)
	if _, err := s.Pool.Exec(t.Context(), `INSERT INTO services (id,code,name,description,endpoint,delivery,environment,credentials)
 SELECT gen_random_uuid(), 'svc-'||i,'KEY Tool','Other','https://example.org','direct','{"HOST":{"from":"endpoint"}}','{}' FROM generate_series(1,2) i`); err != nil {
		t.Fatal(err)
	}
	const path = "/api/v1/services?limit=1&search="
	first := decodeHTTP[api.Services](t, externalRequest(t, server, "GET", path+"key", "", "", 200))
	if len(first.Items) != 1 || first.NextCursor == nil {
		t.Fatal(first)
	}
	var unicodeSearch bool
	if err := s.Pool.QueryRow(t.Context(), "SELECT current_setting('server_encoding') = 'UTF8' AND current_setting('client_encoding') = 'UTF8'").Scan(&unicodeSearch); err != nil {
		t.Fatal(err)
	}
	if !unicodeSearch {
		externalRequest(t, server, "GET", path+"Key", "", "", 422)
		return
	}
	page := decodeHTTP[api.Services](t, externalRequest(t, server, "GET", path+"Key", "", "", 200))
	if len(page.Items) != 1 || page.NextCursor == nil {
		t.Fatal(page)
	}
}

func TestServicePages(t *testing.T) {
	server, s := testServer(t)
	const path = "/api/v1/services"
	if _, err := s.Pool.Exec(t.Context(), `INSERT INTO services (id,code,name,description,endpoint,delivery,environment,credentials)
 SELECT gen_random_uuid(), 'svc-'||lpad(i::text,2,'0'), 'ΠΟΣΕΙΔΩΝ Équipe Report '||i, CASE WHEN i=52 THEN 'Отчёт Last_% Straße' ELSE 'Other' END,
 'https://example.org','direct','{"HOST":{"from":"endpoint"}}','{}' FROM generate_series(1,52) i`); err != nil {
		t.Fatal(err)
	}
	get := func(q string) api.Services {
		t.Helper()
		return decodeHTTP[api.Services](t, externalRequest(t, server, "GET", path+q, "", "", 200))
	}
	first := get("")
	if len(first.Items) != 50 || first.Items[0].Code != "svc-01" || first.PrevCursor != nil || first.NextCursor == nil {
		t.Fatal(first)
	}
	next := "?cursor=" + *first.NextCursor
	last := get(next)
	if len(last.Items) != 2 || last.Items[0].Code != "svc-51" || last.NextCursor != nil || last.PrevCursor == nil {
		t.Fatal(last)
	}
	if !reflect.DeepEqual(get("?cursor="+*last.PrevCursor), first) {
		t.Fatal("backward page changed")
	}
	for _, q := range []string{"?search=STRAẞE", "?search=отЧЁт", "?search=Отчёт+LaSt", "?search=LAST_%25", "?search=REPORT+52", "?search=SVC-52", "?code=absent&code=svc-52"} {
		if p := get(q); len(p.Items) != 1 || p.Items[0].Code != "svc-52" || p.NextCursor != nil || p.PrevCursor != nil {
			t.Fatal(q, p)
		}
	}
	if p := get("?search=STRASSE"); len(p.Items) != 0 {
		t.Fatal(p)
	}
	for _, query := range []string{"éQUipe", "ΠΟΣ", "πος", "ποσ", "RePorT"} {
		unicodePage := get("?search=" + query)
		if unicodePage.NextCursor == nil || len(unicodePage.Items) != 50 {
			t.Fatal(unicodePage)
		}
		end := get("?search=" + query + "&cursor=" + *unicodePage.NextCursor)
		if len(end.Items) != 2 || end.PrevCursor == nil || !reflect.DeepEqual(get("?search="+query+"&cursor="+*end.PrevCursor), unicodePage) {
			t.Fatal(end)
		}
	}
	filtered := get("?code=svc-52&code=svc-01&limit=1")
	if filtered.NextCursor == nil || filtered.Items[0].Code != "svc-01" {
		t.Fatal(filtered)
	}
	if p := get("?code=svc-01&code=svc-52&cursor=" + *filtered.NextCursor); len(p.Items) != 1 || p.Items[0].Code != "svc-52" {
		t.Fatal(p)
	}
	for _, q := range []string{"?code=%ZZ", "?search=%ZZ", "?cursor=%ZZ", "?code=svc-01&code=%ZZ", "?search=a;b"} {
		raw := externalRequest(t, server, "GET", path+q, "", "", 422)
		if !strings.Contains(string(raw), "validation_error") {
			t.Fatal(string(raw))
		}
	}
	for _, q := range []string{"?search=+", "?code=svc-01&search=x", "?code=UP", "?code=ab&code=ab", "?limit=201", "?limit=0", "?limit=1&limit=2", "?cursor=bad", next + "&search=svc", "?cursor=" + *filtered.NextCursor} {
		raw := externalRequest(t, server, "GET", path+q, "", "", 422)
		if strings.Contains(q, "cursor=") && !strings.Contains(string(raw), "invalid_cursor") {
			t.Fatal(string(raw))
		}
	}
	if _, err := s.Pool.Exec(t.Context(), "DELETE FROM services WHERE code>'svc-50'"); err != nil {
		t.Fatal(err)
	}
	empty := get(next)
	if len(empty.Items) != 0 || empty.NextCursor != nil || empty.PrevCursor == nil {
		t.Fatal(empty)
	}
	if p := get("?cursor=" + *empty.PrevCursor); !reflect.DeepEqual(p.Items, first.Items) {
		t.Fatal(p)
	}
	if _, err := s.Pool.Exec(t.Context(), "DELETE FROM services WHERE code='svc-50'"); err != nil {
		t.Fatal(err)
	}
	if p := get("?cursor=" + *empty.PrevCursor); len(p.Items) != 49 {
		t.Fatal(p)
	}
}
