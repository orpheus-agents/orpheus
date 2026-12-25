package client

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"net/http"
	"slices"
)

// ProfileTemplateError identifies a rejected catalog selection. Other errors
// indicate that the client could not complete the catalog lookup.
type ProfileTemplateError struct {
	Code              ErrorDetailCode
	Profile, Template string
	Harness           ProfileHarness
}

func (e *ProfileTemplateError) Error() string {
	if e.Code == IncompatibleHarness {
		return fmt.Sprintf("template %q does not support %s required by profile %q", e.Template, e.Harness, e.Profile)
	}
	return fmt.Sprintf("profile %q, template %q: %s", e.Profile, e.Template, e.Code)
}

// CatalogResponseError reports a failed or malformed catalog response
// without exposing its body.
type CatalogResponseError struct {
	Catalog    string
	StatusCode int
	cause      error
}

func (e *CatalogResponseError) Unwrap() error { return e.cause }

func (e *CatalogResponseError) Error() string {
	return fmt.Sprintf("invalid %s catalog response (HTTP %d)", e.Catalog, e.StatusCode)
}

// selectionEntry only decodes fields used by the preflight check. The generated
// response types cannot distinguish missing or null flags from explicit false.
type selectionEntry struct {
	Name          string            `json:"name"`
	Active        *bool             `json:"active"`
	AccountActive *bool             `json:"account_active"`
	Harness       ProfileHarness    `json:"harness"`
	Harnesses     TemplateHarnesses `json:"harnesses"`
}

func exactSelection(res *http.Response, catalog, name string) (*selectionEntry, error) {
	invalid := &CatalogResponseError{Catalog: catalog, StatusCode: res.StatusCode}
	if res.StatusCode != http.StatusOK {
		return nil, invalid
	}
	var page struct {
		Items      []selectionEntry `json:"items"`
		NextCursor jsontext.Value   `json:"next_cursor"`
		PrevCursor jsontext.Value   `json:"prev_cursor"`
	}
	if err := json.UnmarshalRead(res.Body, &page); err != nil {
		invalid.cause = err
		return nil, invalid
	}
	// Exact-name lookups must return a complete page with both cursors explicitly null.
	if page.Items == nil || len(page.Items) > 1 || page.NextCursor.Kind() != jsontext.KindNull || page.PrevCursor.Kind() != jsontext.KindNull {
		return nil, invalid
	}
	if len(page.Items) == 0 {
		return nil, nil
	}
	item := &page.Items[0]
	if item.Name != name || item.Active == nil {
		return nil, invalid
	}
	return item, nil
}

// ValidateProfileTemplate checks an exact selection against the current catalogs.
// Session creation checks the pair again in its own transaction.
func (c *Client) ValidateProfileTemplate(ctx context.Context, profile, template string) error {
	reject := func(code ErrorDetailCode) *ProfileTemplateError {
		return &ProfileTemplateError{Code: code, Profile: profile, Template: template}
	}
	profiles, err := c.GetProfiles(ctx, &GetProfilesParams{Name: &profile})
	if err != nil {
		return fmt.Errorf("get profile: %w", err)
	}
	p, err := exactSelection(profiles, "profiles", profile)
	_ = profiles.Body.Close()
	if err != nil {
		return err
	}
	if p == nil {
		return reject(ProfileNotFound)
	}
	if p.AccountActive == nil || !p.Harness.Valid() {
		return &CatalogResponseError{Catalog: "profiles", StatusCode: profiles.StatusCode}
	}
	if !*p.Active {
		return reject(ProfileInactive)
	}
	if !*p.AccountActive {
		return reject(AccountInactive)
	}

	templates, err := c.GetTemplates(ctx, &GetTemplatesParams{Name: &template})
	if err != nil {
		return fmt.Errorf("get template: %w", err)
	}
	t, err := exactSelection(templates, "templates", template)
	_ = templates.Body.Close()
	if err != nil {
		return err
	}
	if t == nil {
		return reject(TemplateNotFound)
	}
	if len(t.Harnesses) == 0 || len(t.Harnesses) > 2 {
		return &CatalogResponseError{Catalog: "templates", StatusCode: templates.StatusCode}
	}
	for i, h := range t.Harnesses {
		if !ProfileHarness(h).Valid() || slices.Contains(t.Harnesses[:i], h) {
			return &CatalogResponseError{Catalog: "templates", StatusCode: templates.StatusCode}
		}
	}
	if !*t.Active {
		return reject(TemplateInactive)
	}
	if !slices.Contains(t.Harnesses, string(p.Harness)) {
		failure := reject(IncompatibleHarness)
		failure.Harness = p.Harness
		return failure
	}
	return nil
}
