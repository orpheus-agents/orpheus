package client_test

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/orpheus-agents/orpheus/client"
)

func TestValidateProfileTemplate(t *testing.T) {
	const profile = `{"name":"fast","active":true,"account_active":true,"harness":"codex"}`
	const other = `{"name":"fast","active":true,"account_active":true,"harness":"opencode"}`
	const template = `{"name":"team/base:v1","active":true,"harnesses":["codex"]}`
	const both = `{"name":"team/base:v1","active":true,"harnesses":["opencode","codex"]}`
	for _, tc := range []struct {
		name, profile, template string
		code                    client.ErrorDetailCode
	}{
		{"compatible", profile, template, ""},
		{"universal codex", profile, both, ""},
		{"universal opencode", other, both, ""},
		{"missing profile", "", template, client.ProfileNotFound},
		{"inactive profile", `{"name":"fast","active":false,"account_active":true,"harness":"codex"}`, template, client.ProfileInactive},
		{"inactive account", `{"name":"fast","active":true,"account_active":false,"harness":"codex"}`, template, client.AccountInactive},
		{"missing template", profile, "", client.TemplateNotFound},
		{"inactive template", profile, `{"name":"team/base:v1","active":false,"harnesses":["codex"]}`, client.TemplateInactive},
		{"mismatch", other, template, client.IncompatibleHarness},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				item := tc.profile
				switch r.URL.RequestURI() {
				case "/api/v1/profiles?name=fast":
				case "/api/v1/templates?name=team%2Fbase%3Av1":
					item = tc.template
				default:
					t.Errorf("unexpected request %s", r.URL)
				}
				_, _ = fmt.Fprintf(w, `{"items":[%s],"next_cursor":null,"prev_cursor":null}`, item)
			}))
			defer server.Close()
			c, err := client.NewClient(server.URL)
			if err != nil {
				t.Fatal(err)
			}
			err = c.ValidateProfileTemplate(t.Context(), "fast", "team/base:v1")
			if tc.code == "" {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			e, ok := errors.AsType[*client.ProfileTemplateError](err)
			if !ok || e.Code != tc.code || e.Profile != "fast" || e.Template != "team/base:v1" || e.Error() == "" {
				t.Fatal(err)
			}
			if e.Code == client.IncompatibleHarness && e.Harness != client.ProfileHarnessOpencode {
				t.Fatal(e)
			}
		})
	}
}

func TestProfileTemplateLookupFailure(t *testing.T) {
	for _, status := range []int{200, 401, 503} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			_, _ = fmt.Fprint(w, `{}`)
		}))
		c, err := client.NewClient(server.URL)
		if err != nil {
			t.Fatal(err)
		}
		err = c.ValidateProfileTemplate(t.Context(), "fast", "base")
		failure, ok := errors.AsType[*client.CatalogResponseError](err)
		if !ok || failure.StatusCode != status {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		if err := c.ValidateProfileTemplate(ctx, "fast", "base"); !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
		server.Close()
	}
}

func TestMalformedTemplateHarnesses(t *testing.T) {
	for _, list := range []string{`null`, `[]`, `["unexpected"]`, `["unexpected","codex"]`, `["codex",null]`, `["codex","codex"]`, `["codex","opencode","codex"]`} {
		t.Run(list, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if r.URL.Path == "/api/v1/profiles" {
					_, _ = fmt.Fprint(w, `{"prev_cursor":null,"next_cursor":null,"items":[{"name":"fast","active":true,"account_active":true,"harness":"codex"}]}`)
					return
				}
				_, _ = fmt.Fprintf(w, `{"prev_cursor":null,"next_cursor":null,"items":[{"name":"base","active":true,"harnesses":%s}]}`, list)
			}))
			defer server.Close()
			c, err := client.NewClient(server.URL)
			if err != nil {
				t.Fatal(err)
			}
			err = c.ValidateProfileTemplate(t.Context(), "fast", "base")
			failure, ok := errors.AsType[*client.CatalogResponseError](err)
			if !ok || failure.Catalog != "templates" {
				t.Fatal(err)
			}
		})
	}
}

// Fail after a successful HTTP status, while the decoder is reading the page.
func TestCatalogBodyFailure(t *testing.T) {
	for _, catalog := range []string{"profiles", "templates"} {
		for _, cause := range []error{context.Canceled, context.DeadlineExceeded, nil} {
			t.Run(fmt.Sprintf("%s/%v", catalog, cause), func(t *testing.T) {
				c, err := client.NewClient("https://example.test", client.WithHTTPClient(catalogTransport{catalog, cause}))
				if err != nil {
					t.Fatal(err)
				}
				err = c.ValidateProfileTemplate(t.Context(), "fast", "base")
				failure, ok := errors.AsType[*client.CatalogResponseError](err)
				if !ok || failure.Catalog != catalog || strings.Contains(err.Error(), "private") {
					t.Fatal(err)
				}
				if cause != nil && !errors.Is(err, cause) {
					t.Fatalf("lost cause: %v", err)
				}
			})
		}
	}
}

type catalogTransport struct {
	catalog string
	cause   error
}

func (tr catalogTransport) Do(r *http.Request) (*http.Response, error) {
	var body io.Reader = strings.NewReader(`{"prev_cursor":null,"next_cursor":null,"items":[{"name":"fast","active":true,"account_active":true,"harness":"codex"}]}`)
	if r.URL.Path == "/api/v1/"+tr.catalog {
		body = strings.NewReader(`{"private":`)
		if tr.cause != nil {
			body = io.MultiReader(body, iotest.ErrReader(tr.cause))
		}
	}
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(body)}, nil
}

func checkInvalidCatalog(t *testing.T, catalog string, change func(page, item map[string]any)) {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		item := map[string]any{"name": "fast", "active": true, "account_active": true, "harness": "codex"}
		if r.URL.Path == "/api/v1/templates" {
			item = map[string]any{"name": "base", "active": true, "harnesses": []string{"codex"}}
		}
		page := map[string]any{"items": []any{item}, "next_cursor": nil, "prev_cursor": nil}
		if r.URL.Path == "/api/v1/"+catalog {
			change(page, item)
		}
		if err := json.MarshalWrite(w, page); err != nil {
			t.Error(err)
		}
	}))
	defer server.Close()
	c, err := client.NewClient(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	err = c.ValidateProfileTemplate(t.Context(), "fast", "base")
	if failure, ok := errors.AsType[*client.CatalogResponseError](err); !ok || failure.Catalog != catalog {
		t.Fatal(err)
	}
}

func TestMissingCatalogActivity(t *testing.T) {
	for _, tc := range []struct{ catalog, field string }{
		{"profiles", "active"}, {"profiles", "account_active"}, {"templates", "active"},
	} {
		for _, null := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/%s/null=%t", tc.catalog, tc.field, null), func(t *testing.T) {
				checkInvalidCatalog(t, tc.catalog, func(_, item map[string]any) {
					if null {
						item[tc.field] = nil
					} else {
						delete(item, tc.field)
					}
				})
			})
		}
	}
}

func TestIncompleteSelectionPage(t *testing.T) {
	for _, catalog := range []string{"profiles", "templates"} {
		for _, field := range []string{"next_cursor", "prev_cursor"} {
			for _, empty := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%s/empty=%t", catalog, field, empty), func(t *testing.T) {
					checkInvalidCatalog(t, catalog, func(page, _ map[string]any) {
						delete(page, field)
						if empty {
							page["items"] = []any{}
						}
					})
				})
			}
		}
	}
}
