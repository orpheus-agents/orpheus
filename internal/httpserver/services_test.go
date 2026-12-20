//go:build integration

package httpserver

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/orpheus-agents/orpheus/internal/config"
)

func TestServicesCatalog(t *testing.T) {
	_, s := testServer(t)
	s.Deployment.Services = map[string]config.Service{"toml": {}}
	s.Settings.PublicAPIKeys = []string{"key"}
	s.Settings.BrowserAuth.Mode = "anonymous"
	handler, err := Handler(s, t.Context(), NewHTTPMetrics())
	if err != nil {
		t.Fatal(err)
	}
	for _, auth := range []string{"", "Bearer key", "Bearer invalid"} {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/services", nil)
		if auth != "" {
			req.Header.Set("Authorization", auth)
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		if auth == "Bearer invalid" {
			if w.Code != 401 {
				t.Fatal(w.Code)
			}
			continue
		}
		if w.Code != 200 || w.Header().Get("Cache-Control") != "no-store" {
			t.Fatal(w.Code, w.Body.String())
		}
		assertCatalogJSON(t, w.Body.Bytes(), `{"items":[]}`)
	}
}
