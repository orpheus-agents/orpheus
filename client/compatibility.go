package client

import (
	"context"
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
}

func (e *CatalogResponseError) Error() string {
	return fmt.Sprintf("invalid %s catalog response (HTTP %d)", e.Catalog, e.StatusCode)
}

// ValidateProfileTemplate checks an exact selection against the current catalogs.
// Session creation checks the pair again in its own transaction.
func (c *Client) ValidateProfileTemplate(ctx context.Context, profile, template string) error {
	api := ClientWithResponses{ClientInterface: c}
	profiles, err := api.GetProfilesWithResponse(ctx, &GetProfilesParams{Name: &profile})
	if err != nil {
		return fmt.Errorf("get profile: %w", err)
	}
	pp := profiles.JSON200
	if profiles.StatusCode() != http.StatusOK || pp == nil || pp.Items == nil || len(pp.Items) > 1 || len(pp.Items) == 1 && pp.Items[0].Name != profile {
		return &CatalogResponseError{"profiles", profiles.StatusCode()}
	}
	reject := func(code ErrorDetailCode) *ProfileTemplateError {
		return &ProfileTemplateError{Code: code, Profile: profile, Template: template}
	}
	if len(pp.Items) == 0 {
		return reject(ProfileNotFound)
	}
	p := pp.Items[0]
	if !p.Active {
		return reject(ProfileInactive)
	}
	if !p.AccountActive {
		return reject(AccountInactive)
	}
	if !p.Harness.Valid() {
		return &CatalogResponseError{"profiles", profiles.StatusCode()}
	}

	templates, err := api.GetTemplatesWithResponse(ctx, &GetTemplatesParams{Name: &template})
	if err != nil {
		return fmt.Errorf("get template: %w", err)
	}
	tp := templates.JSON200
	if templates.StatusCode() != http.StatusOK || tp == nil || tp.Items == nil || len(tp.Items) > 1 || len(tp.Items) == 1 && tp.Items[0].Name != template {
		return &CatalogResponseError{"templates", templates.StatusCode()}
	}
	if len(tp.Items) == 0 {
		return reject(TemplateNotFound)
	}
	t := tp.Items[0]
	if len(t.Harnesses) == 0 || len(t.Harnesses) > 2 {
		return &CatalogResponseError{"templates", templates.StatusCode()}
	}
	for i, h := range t.Harnesses {
		if !ProfileHarness(h).Valid() || slices.Contains(t.Harnesses[:i], h) {
			return &CatalogResponseError{"templates", templates.StatusCode()}
		}
	}
	if !t.Active {
		return reject(TemplateInactive)
	}
	if !slices.Contains(t.Harnesses, string(p.Harness)) {
		failure := reject(IncompatibleHarness)
		failure.Harness = p.Harness
		return failure
	}
	return nil
}
