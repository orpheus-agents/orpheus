package broker

import (
	"bufio"
	"context"
	"encoding/base64"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/http/httptrace"
	"net/url"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/orpheus-agents/orpheus/internal/broker/token"
	"github.com/orpheus-agents/orpheus/internal/diagnostic"
	"github.com/orpheus-agents/orpheus/internal/secret"
	"github.com/orpheus-agents/orpheus/internal/store/db"
)

type accessStore struct {
	row      db.BrokerAccessRow
	services map[uuid.UUID]db.BrokerAccessRow
	cipher   *secret.Cipher
	err      error
	history  chan db.RecordBrokerRequestParams
	hold     <-chan struct{}
}

func (s *accessStore) BrokerAccess(_ context.Context, args db.BrokerAccessParams) (db.BrokerAccessRow, error) {
	row, ok := s.services[args.ServiceID]
	if !ok {
		return db.BrokerAccessRow{}, pgx.ErrNoRows
	}
	row.RunID, row.Phase, row.AccessUntil = s.row.RunID, s.row.Phase, s.row.AccessUntil
	return row, s.err
}

func (s *accessStore) setSecret(t *testing.T, service db.Service, values map[string]string) {
	t.Helper()
	v, err := s.cipher.EncryptService(service.ID, values)
	if err != nil {
		t.Fatal(err)
	}
	s.services[service.ID] = db.BrokerAccessRow{Service: service, Nonce: v.Nonce, Ciphertext: v.Ciphertext}
}
func (s *accessStore) RecordBrokerRequest(_ context.Context, v db.RecordBrokerRequestParams) (int64, error) {
	if s.hold != nil {
		<-s.hold
	}
	s.history <- v
	return 12, nil
}

func fixture(t *testing.T, endpoint string) (*Handler, *accessStore, map[string]string) {
	t.Helper()
	key, err := token.ParseKey(base64.URLEncoding.EncodeToString(make([]byte, 32)))
	if err != nil {
		t.Fatal(err)
	}
	sid := uuid.New()
	cipher, err := secret.New(base64.URLEncoding.EncodeToString(make([]byte, 32)))
	if err != nil {
		t.Fatal(err)
	}
	q := &accessStore{row: db.BrokerAccessRow{RunID: uuid.New(), Phase: "agent", AccessUntil: time.Now().Add(time.Minute)}, history: make(chan db.RecordBrokerRequestParams, 10), services: map[uuid.UUID]db.BrokerAccessRow{}, cipher: cipher}
	tokens := map[string]string{}
	for _, auth := range []string{"header", "bearer", "basic"} {
		service := db.Service{ID: uuid.New(), Code: auth, Name: auth, Description: "Test service", Endpoint: endpoint + "/v1", Delivery: "broker", Environment: []byte(`{"URL":{"from":"endpoint"}}`), Credentials: []byte(`{"key":"TOKEN"}`)}
		switch auth {
		case "basic":
			service.Broker = []byte(`{"auth":"basic"}`)
			service.Credentials = []byte(`{"username":"USER_NAME","password":"PASSWORD"}`)
			q.setSecret(t, service, map[string]string{"username": "real-name", "password": "real-pass"})
		case "header":
			service.Broker = []byte(`{"auth":"header","header":"X-Test-Key"}`)
			q.setSecret(t, service, map[string]string{"key": "first-secret"})
		case "bearer":
			service.Broker = []byte(`{"auth":"bearer"}`)
			q.setSecret(t, service, map[string]string{"key": "second-secret"})
		}
		tokens[auth] = key.Sign(sid, service.ID)
	}
	h := New(key, q, cipher)
	t.Cleanup(h.transport.CloseIdleConnections)
	t.Cleanup(h.Wait)
	return h, q, tokens
}

func TestBrokerLogsOmitRequestTarget(t *testing.T) {
	var logs strings.Builder
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })

	upstream := httptest.NewServer(http.NotFoundHandler())
	defer upstream.Close()
	h, q, tokens := fixture(t, upstream.URL)
	const target = "/v1/users/customer%40example.org?search=private"
	r := httptest.NewRequest(http.MethodGet, target, nil)
	r.Header.Set("X-Test-Key", tokens["header"])
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	h.Wait()
	if w.Code != http.StatusNotFound {
		t.Fatalf("unexpected status %d", w.Code)
	}
	if len(q.history) != 1 {
		t.Fatalf("expected one history entry, got %d", len(q.history))
	}
	if entry := <-q.history; entry.RequestTarget == nil || *entry.RequestTarget != target {
		t.Fatal("request target missing from run history")
	}
	line := logs.String()
	if !strings.Contains(line, `"broker_request_id":12`) || !strings.Contains(line, q.row.RunID.String()) {
		t.Fatalf("missing correlation IDs in log: %s", line)
	}
	if strings.Contains(line, "customer") || strings.Contains(line, "private") {
		t.Fatalf("request target in log: %s", line)
	}
}

func TestAccessFailureLogsOnlySafeDiagnostics(t *testing.T) {
	var logs strings.Builder
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	h, q, tokens := fixture(t, "https://example.invalid")
	q.err = &pgconn.PgError{Code: "08006", Message: "private db error"}
	r := httptest.NewRequest(http.MethodPost, "/private?key=private", nil)
	r.Header.Set("X-Test-Key", tokens["header"])
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	h.Wait()
	line := logs.String()
	if w.Code != http.StatusServiceUnavailable || len(q.history) != 0 || !strings.Contains(line, "Broker access lookup failed") || !strings.Contains(line, "SQLSTATE=08006") || !strings.Contains(line, "session_id") {
		t.Fatalf("unexpected access failure: status %d, logs %s", w.Code, line)
	}
	if strings.Contains(line, "private") || strings.Contains(line, tokens["header"]) || strings.Contains(w.Body.String(), "08006") || strings.Contains(w.Body.String(), "private") {
		t.Fatal("sensitive access failure details disclosed")
	}
}

func TestProxy(t *testing.T) {
	body := strings.Repeat("data", 1<<16)
	const path = "/v1/items%2F123?limit=1&api_key=hide+all&limit=2&flag&empty="
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, err := io.ReadAll(r.Body)
		if err != nil || string(data) != body || r.Method != "POST" || r.RequestURI != path || r.Host == "client.invalid" || r.Header.Get("X-Forwarded-Host") != "" || r.Header.Get("Forwarded") != "" || r.Header.Get("X-Forwarded-Port") != "" || r.Header.Get("X-Private") != "" {
			t.Error("wrong request")
		}
		switch r.Header.Get("X-Service") {
		case "header":
			if r.Header.Get("X-Test-Key") != "first-secret" {
				t.Error("header")
			}
		case "bearer":
			if r.Header.Get("Authorization") != "Bearer second-secret" {
				t.Error("bearer")
			}
		case "basic":
			u, p, ok := r.BasicAuth()
			if !ok || u != "real-name" || p != "real-pass" {
				t.Error("basic")
			}
		default:
			t.Error("missing application header")
		}
		w.Header().Set("Location", "/other")
		w.WriteHeader(307)
		_, _ = io.WriteString(w, "redirect")
	}))
	defer upstream.Close()
	h, q, tokens := fixture(t, upstream.URL)
	for auth, v := range tokens {
		r := httptest.NewRequest("POST", path, strings.NewReader(body))
		r.Host = "client.invalid"
		r.Header.Set("X-Service", auth)
		r.Header.Set("X-Forwarded-Host", "untrusted")
		r.Header.Set("X-Forwarded-Port", "wrong")
		r.Header.Set("Forwarded", "untrusted")
		r.Header.Set("Connection", "X-Private")
		r.Header.Set("X-Private", "hide")
		switch auth {
		case "header":
			r.Header.Set("x-test-key", v)
		case "basic":
			r.SetBasicAuth("broker", v)
		case "bearer":
			r.Header.Set("Authorization", "Bearer "+v)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != 307 || w.Body.String() != "redirect" || w.Header().Get("Location") != "/other" {
			t.Fatal(w.Code)
		}
		item := <-q.history
		if item.Outcome != "upstream" || *item.HttpStatus != 307 || item.RunID != q.row.RunID || q.services[item.ServiceID].Service.Code != auth || item.RequestTarget == nil || *item.RequestTarget != "/v1/items%2F123?limit=1&api_key=[REDACTED]&limit=2&flag&empty=" {
			t.Fatalf("bad history: %+v", item)
		}
	}
	metrics := httptest.NewRecorder()
	h.Metrics().ServeHTTP(metrics, httptest.NewRequest("GET", "/metrics", nil))
	bodyText := metrics.Body.String()
	if metrics.Code != http.StatusOK || strings.Contains(bodyText, "/v1") {
		t.Fatalf("unexpected metrics response (status %d)", metrics.Code)
	}
	names := []string{"orpheus_broker_requests_total", "orpheus_broker_request_duration_seconds_count", "go_goroutines"}
	if runtime.GOOS == "linux" {
		names = append(names, "process_cpu_seconds_total")
	}
	for _, name := range names {
		if !strings.Contains(bodyText, "\n"+name) {
			t.Errorf("missing metric %s", name)
		}
	}
}

func TestDenied(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("unexpected upstream call") }))
	defer upstream.Close()
	h, q, tokens := fixture(t, upstream.URL)
	valid := tokens["header"]
	check := func(expected int, v string, modify func(*http.Request)) {
		t.Helper()
		r := httptest.NewRequest("GET", "/metrics", nil)
		r.Header.Set("X-Test-Key", v)
		if modify != nil {
			modify(r)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != expected {
			t.Fatalf("want %d got %d", expected, w.Code)
		}
	}
	check(401, "", nil)
	check(401, valid+"x", nil)
	check(401, valid, func(r *http.Request) { r.Header.Set("Referer", "https://example.test/"+tokens["bearer"]) })
	check(401, tokens["bearer"], nil)
	check(401, valid, func(r *http.Request) { r.Header.Add("X-Test-Key", valid) })
	check(401, valid, func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+tokens["bearer"]) })
	check(403, h.key.Sign(uuid.New(), uuid.New()), nil)
	q.err = pgx.ErrNoRows
	check(403, valid, nil)
	q.err = errors.New("database")
	check(503, valid, nil)
	if len(q.history) != 0 {
		t.Fatal("unattributed request in history")
	}
	q.err = nil
	check(403, valid, func(r *http.Request) { r.URL.Scheme = "https"; r.URL.Host = "invalid.example" })
	check(403, valid, func(r *http.Request) { r.Header.Set("Upgrade", "websocket") })
	check(403, valid, func(r *http.Request) { r.Method = http.MethodConnect })
	_, id, _ := h.key.Verify(valid)
	q.setSecret(t, q.services[id].Service, map[string]string{"key": ""})
	check(503, valid, nil)
	q.row.AccessUntil = time.Now()
	check(403, valid, nil)
	h.Wait()
	if len(q.history) != 5 {
		t.Fatal("missing audit record")
	}
}

func TestRedaction(t *testing.T) {
	_, _, tokens := fixture(t, "http://internal")
	redactor := new(diagnostic.Redactor)
	redactor.Add("first-secret", "real-pass")
	for raw, want := range map[string]string{
		"/a%2fb?key%252f=val%252a":                 "/a%2fb?key%252f=val%252a",
		"/real%2dpass":                             "",
		"/a?page=1&password=hello+there&page=2":    "/a?page=1&password=[REDACTED]&page=2",
		"/a?q=a%26b%3Dc&token=comma,tail":          "/a?q=a%26b%3Dc&token=[REDACTED]",
		"/a?first-secret=foo&param=first%2Dsecret": "/a?[REDACTED]&param=[REDACTED]",
		"/a?foo=" + tokens["basic"]:                "/a?foo=[REDACTED]",
		"/real%2Dpass":                             "", "/" + tokens["bearer"]: "", "/a?fail=%ZZ": "", "/" + strings.Repeat("a", 65537): "",
	} {
		u, err := url.Parse(raw)
		if err != nil {
			t.Fatal(err)
		}
		v := target(u, redactor)
		if want == "" && v != nil || want != "" && (v == nil || *v != want) {
			t.Fatalf("wrong redaction, expected %q", want)
		}
	}
}

func TestStreamDeadline(t *testing.T) {
	for _, started := range []bool{false, true} {
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if started {
				w.WriteHeader(201)
				_ = http.NewResponseController(w).Flush()
			}
			<-r.Context().Done()
		}))
		h, q, tokens := fixture(t, upstream.URL)
		server := httptest.NewServer(h)
		r, err := http.NewRequestWithContext(t.Context(), "GET", server.URL+"/", nil)
		if err != nil {
			t.Fatal(err)
		}
		r.Header.Set("X-Test-Key", tokens["header"])
		q.row.AccessUntil = time.Now().Add(300 * time.Millisecond)
		resp, err := server.Client().Do(r)
		if err != nil {
			t.Fatal(err)
		}
		_, readErr := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		server.Close()
		upstream.Close()
		item := <-q.history
		if item.Outcome != "timeout" || int(*item.HttpStatus) != resp.StatusCode || started && (resp.StatusCode != 201 || readErr == nil) || !started && resp.StatusCode != 504 {
			t.Fatalf("started=%v status=%d outcome=%v err=%v", started, resp.StatusCode, item.Outcome, readErr)
		}
	}
}

func TestIndependentServicesAndKeyRotation(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Header.Get("Authorization") == "Bearer second-secret":
			w.WriteHeader(404)
		case r.Header.Get("X-Test-Key") == "rotated-secret":
			w.WriteHeader(503)
		default:
			t.Error("wrong credential")
		}
	}))
	h, q, tokens := fixture(t, upstream.URL)
	call := func(auth string, status int, outcome string) {
		t.Helper()
		r := httptest.NewRequest("GET", "/health", nil)
		if auth == "bearer" {
			r.Header.Set("Authorization", "Bearer "+tokens[auth])
		} else {
			r.Header.Set("X-Test-Key", tokens[auth])
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		entry := <-q.history
		if w.Code != status || entry.Outcome != outcome || (outcome == "unavailable" && entry.RequestTarget != nil) || (outcome != "unavailable" && (entry.RequestTarget == nil || *entry.RequestTarget != "/health")) {
			t.Fatal(w.Code, entry)
		}
	}
	_, id, _ := h.key.Verify(tokens["header"])
	service := q.services[id].Service
	q.setSecret(t, service, map[string]string{"key": ""})
	call("header", 503, "unavailable")
	call("bearer", 404, "upstream")
	q.setSecret(t, service, map[string]string{"key": "rotated-secret"})
	call("header", 503, "upstream")
	upstream.Close()
	call("header", 502, "transport_error")
}

func TestSharedOriginDoesNotForwardCookies(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Cookie") != "" {
			t.Error("cookie reached upstream")
		}
		w.Header().Set("Cache-Control", "public, max-age=3600")
		w.Header().Set("CDN-Cache-Control", "public")
		http.SetCookie(w, &http.Cookie{Name: "session", Value: "private", Path: "/"})
	}))
	defer upstream.Close()
	h, _, tokens := fixture(t, upstream.URL)
	server := httptest.NewServer(h)
	defer server.Close()
	client := server.Client()
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	client.Jar = jar
	for _, auth := range []string{"header", "bearer"} {
		req, err := http.NewRequestWithContext(t.Context(), "GET", server.URL, nil)
		if err != nil {
			t.Fatal(err)
		}
		if auth == "header" {
			req.Header.Set("X-Test-Key", tokens[auth])
			req.AddCookie(&http.Cookie{Name: "manual", Value: "private"})
		} else {
			req.Header.Set("Authorization", "Bearer "+tokens[auth])
		}
		res, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = res.Body.Close()
		if res.Header.Get("Cache-Control") != "no-store" || res.Header.Get("CDN-Cache-Control") != "" {
			t.Fatal("cacheable broker response")
		}
		if res.StatusCode != 200 || len(res.Cookies()) != 0 || len(jar.Cookies(req.URL)) != 0 {
			t.Fatal("unexpected response or cookie")
		}
	}
}

func TestFlushBeforeHistory(t *testing.T) {
	for _, mode := range []string{"fixed", "chunked"} {
		t.Run(mode, func(t *testing.T) {
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if mode == "fixed" {
					w.Header().Set("Content-Length", "2")
				} else {
					w.Header().Set("Trailer", "X-Complete")
					_ = http.NewResponseController(w).Flush()
				}
				_, _ = io.WriteString(w, "ok")
				if mode == "chunked" {
					w.Header().Set("X-Complete", "yes")
				}
			}))
			defer upstream.Close()
			h, q, tokens := fixture(t, upstream.URL)
			hold := make(chan struct{})
			q.hold = hold
			server := httptest.NewServer(h)
			defer server.Close()
			defer close(hold)
			req, err := http.NewRequestWithContext(t.Context(), "GET", server.URL, nil)
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("X-Test-Key", tokens["header"])
			client := server.Client()
			client.Timeout = 2 * time.Second
			q.row.AccessUntil = time.Now().Add(time.Second)
			res, err := client.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = res.Body.Close() }()
			data, err := io.ReadAll(res.Body)
			if err != nil || string(data) != "ok" {
				t.Fatal(string(data), err)
			}
			if mode == "chunked" && (res.Proto != "HTTP/1.1" || res.Trailer.Get("X-Complete") != "yes") {
				t.Fatal("missing terminating chunk or trailer")
			}
		})
	}
}

func TestConnectionReuseAfterBrokerRejection(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()
	for _, protocol := range []string{"HTTP/1.1", "HTTP/2.0"} {
		t.Run(protocol, func(t *testing.T) {
			h, _, tokens := fixture(t, upstream.URL)
			server := httptest.NewUnstartedServer(h)
			server.EnableHTTP2 = protocol == "HTTP/2.0"
			server.StartTLS()
			defer server.Close()

			check := func(key string, status int, reuse bool) {
				t.Helper()
				var reused bool
				ctx := httptrace.WithClientTrace(t.Context(), &httptrace.ClientTrace{
					GotConn: func(info httptrace.GotConnInfo) { reused = info.Reused },
				})
				req, err := http.NewRequestWithContext(ctx, "GET", server.URL, nil)
				if err != nil {
					t.Fatal(err)
				}
				if key != "" {
					req.Header.Set("X-Test-Key", key)
				}
				res, err := server.Client().Do(req)
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = res.Body.Close() }()
				if _, err := io.Copy(io.Discard, res.Body); err != nil {
					t.Fatal(err)
				}
				if res.Proto != protocol || res.StatusCode != status || reused != reuse {
					t.Fatalf("got %s %d reused=%t, want %s %d reused=%t", res.Proto, res.StatusCode, reused, protocol, status, reuse)
				}
			}
			check("", 401, false)
			check(tokens["header"], 200, server.EnableHTTP2)
			check(tokens["header"], 200, true)
		})
	}
}

func TestRejectedUploadDoesNotWaitForBody(t *testing.T) {
	h, _, _ := fixture(t, "http://internal")
	server := httptest.NewServer(h)
	defer server.Close()
	conn, err := new(net.Dialer).DialContext(t.Context(), "tcp", server.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	if err := conn.SetDeadline(time.Now().Add(4 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(conn, "POST / HTTP/1.1\r\nHost: broker\r\nContent-Length: 42\r\n\r\nx"); err != nil {
		t.Fatal(err)
	}
	res, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode != 401 || res.Header.Get("Cache-Control") != "no-store" {
		t.Fatal(res.StatusCode)
	}
}

type hintRecorder struct {
	*httptest.ResponseRecorder
	deadline     time.Time
	hintDeadline time.Time
	cookie       string
}

func (w *hintRecorder) SetWriteDeadline(d time.Time) error { w.deadline = d; return nil }
func (w *hintRecorder) WriteHeader(code int) {
	if code == http.StatusEarlyHints {
		w.hintDeadline = w.deadline
		w.cookie = w.Header().Get("Set-Cookie")
		return
	}
	w.ResponseRecorder.WriteHeader(code)
}
func TestEarlyHintsUseForwardingDeadline(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Set-Cookie", "private=1")
		w.WriteHeader(http.StatusEarlyHints)
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()
	h, q, tokens := fixture(t, upstream.URL)
	r := httptest.NewRequest("GET", "/early", nil)
	r.Header.Set("X-Test-Key", tokens["header"])
	w := &hintRecorder{ResponseRecorder: httptest.NewRecorder()}
	h.ServeHTTP(w, r)
	if !w.hintDeadline.Equal(q.row.AccessUntil) || w.cookie != "" || w.Code != 200 {
		t.Fatalf("invalid early hints: deadline=%v, status=%d", w.hintDeadline, w.Code)
	}
}

func TestResponseBeforeUploadCompletes(t *testing.T) {
	t.Run("fixed", func(t *testing.T) { earlyResponse(t, false) })
	t.Run("chunked", func(t *testing.T) { earlyResponse(t, true) })
}

func earlyResponse(t *testing.T, chunked bool) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		control := http.NewResponseController(w)
		if err := control.EnableFullDuplex(); err != nil {
			t.Error(err)
			return
		}
		if _, err := io.ReadFull(r.Body, make([]byte, 1)); err != nil {
			t.Error(err)
			return
		}
		if chunked {
			w.Header().Set("Trailer", "X-Complete")
			_ = control.Flush()
			_, _ = io.WriteString(w, "ok")
			w.Header().Set("X-Complete", "yes")
			return
		}
		w.Header().Set("Content-Length", "2")
		_, _ = io.WriteString(w, "ok")
		_ = control.Flush()
		_, _ = io.Copy(io.Discard, r.Body)
	}))
	defer upstream.Close()
	h, q, tokens := fixture(t, upstream.URL)
	server := httptest.NewServer(h)
	defer server.Close()
	conn, err := new(net.Dialer).DialContext(t.Context(), "tcp", server.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	q.row.AccessUntil = time.Now().Add(2 * time.Second)
	if err := conn.SetDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(conn, "POST / HTTP/1.1\r\nHost: broker\r\nX-Test-Key: "+tokens["header"]+"\r\nContent-Length: 2\r\n\r\nx"); err != nil {
		t.Fatal(err)
	}
	res, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	data, err := io.ReadAll(res.Body)
	if err != nil || string(data) != "ok" {
		t.Fatal(string(data), err)
	}
	if chunked {
		if res.Trailer.Get("X-Complete") != "yes" {
			t.Fatal("missing response trailer")
		}
	} else if _, err := io.WriteString(conn, "y"); err != nil {
		t.Fatal(err)
	}
	select {
	case entry := <-q.history:
		if entry.Outcome != "upstream" {
			t.Fatal(entry.Outcome)
		}
	case <-time.After(4 * time.Second):
		t.Fatal("missing history")
	}
}

func TestHeaderScope(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer second-secret" || r.Header.Get("Accept") != "application/json" {
			t.Error("wrong forwarded headers")
		}
		w.WriteHeader(204)
	}))
	defer upstream.Close()
	scoped, q, tokens := fixture(t, upstream.URL)
	_, id, _ := scoped.key.Verify(tokens["header"])
	row := q.services[id]
	row.Service.Broker = []byte(`{"auth":"header","header":"Accept"}`)
	q.services[id] = row
	for _, tc := range []struct {
		values []string
		want   int
	}{
		{[]string{"application/json"}, 204},
		{[]string{"application/json", "text/plain"}, 204},
		{[]string{tokens["header"]}, 401},
		{[]string{"application/json", tokens["header"]}, 401},
		{[]string{"application/json, " + tokens["header"]}, 401},
	} {
		r := httptest.NewRequest("GET", "/items", nil)
		r.Header.Set("Authorization", "Bearer "+tokens["bearer"])
		r.Header["Accept"] = tc.values
		r.Header.Set("Referer", "https://example.test/orb1.settings")
		w := httptest.NewRecorder()
		scoped.ServeHTTP(w, r)
		if w.Code != tc.want {
			t.Fatalf("status=%d, want %d", w.Code, tc.want)
		}
	}
}

func TestServiceIdentityChangeRevokesOldToken(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(204) }))
	defer upstream.Close()
	h, q, tokens := fixture(t, upstream.URL)
	sid, oldID, ok := h.key.Verify(tokens["header"])
	service := q.services[oldID].Service
	if !ok || oldID != service.ID {
		t.Fatal("bad fixture")
	}
	check := func(value string, want int) {
		t.Helper()
		req := httptest.NewRequest("GET", "/items", nil)
		req.Header.Set("X-Test-Key", value)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		h.Wait()
		if w.Code != want {
			t.Fatalf("status %d, want %d", w.Code, want)
		}
	}
	check(tokens["header"], 204)
	delete(q.services, oldID)
	service.ID = uuid.New()
	q.setSecret(t, service, map[string]string{"key": "first-secret"})
	check(tokens["header"], 403)
	current := h.key.Sign(sid, service.ID)
	check(current, 204)
	if first, second := <-q.history, <-q.history; first.ServiceID != oldID || second.ServiceID != service.ID {
		t.Fatal("history attributed to the wrong service")
	}
}
