package broker

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestRedirectPolicy(t *testing.T) {
	for _, tc := range []struct{ location, want string }{
		{"https://API.example:443/a%2Fb?q=1#here", "/a%2Fb?q=1#here"},
		{"//api.example/ok", "/ok"},
		{"../list", "/list"},
		{"?page=2", "/v1/items?page=2"},
		{"https://api.example", "/"},
		{"http://api.example/", ""},
		{"https://api.example:444/", ""},
		{"https://user@api.example/", ""},
		{"//other.example/path", ""},
		{"///other.example/path", ""},
		{"https://api.example//other.example", ""},
		{"/%2Fother.example", ""},
		{"/\\other.example", ""},
		{"malformed%zz", ""},
		{"data:text/plain,foo", ""},
	} {
		r := &http.Response{StatusCode: 302, Request: httptest.NewRequest("GET", "https://api.example/v1/items", nil), Header: http.Header{"Location": {tc.location}}}
		filterRedirect(r)
		if got := r.Header.Get("Location"); got != tc.want {
			t.Errorf("%q: got %q want %q", tc.location, got, tc.want)
		}
	}
}

func TestRedirectClient(t *testing.T) {
	external := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("client followed external redirect") }))
	defer external.Close()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Test-Key") != "first-secret" {
			t.Error("wrong credential")
		}
		switch r.URL.Path {
		case "/start":
			w.Header().Set("Location", "http://"+r.Host+"/next")
			w.WriteHeader(302)
		case "/next":
			w.Header().Set("Location", external.URL+"/private")
			w.WriteHeader(307)
			_, _ = io.WriteString(w, "moved")
		default:
			t.Error("wrong path")
		}
	}))
	defer upstream.Close()
	h, q, tokens := fixture(t, upstream.URL)
	server := httptest.NewServer(h)
	defer server.Close()
	req, err := http.NewRequestWithContext(t.Context(), "GET", server.URL+"/start", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("X-Test-Key", tokens["header"])
	res, err := server.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	body, err := io.ReadAll(res.Body)
	if err != nil || string(body) != "moved" || res.StatusCode != 307 || res.Header.Get("Location") != "" || res.Request.URL.String() != server.URL+"/next" {
		t.Fatal(res.StatusCode, err)
	}
	server.Close()
	h.Wait()
	if len(q.history) != 2 {
		t.Fatal("both requests must pass through broker")
	}
}
