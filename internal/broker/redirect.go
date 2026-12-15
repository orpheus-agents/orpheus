package broker

import (
	"net/http"
	"net/url"
	"strings"
)

// Clients can copy credentials, especially custom headers, across redirects.
// Only return origin-relative destinations on the original upstream. Never
// build the public origin from untrusted client or forwarding headers.
func filterRedirect(resp *http.Response) {
	if resp.StatusCode < 300 || resp.StatusCode >= 400 {
		return
	}
	locations := resp.Header.Values("Location")
	resp.Header.Del("Location")
	if len(locations) != 1 || locations[0] == "" || strings.ContainsAny(locations[0], "\\\r\n\t") {
		return
	}
	ref, err := url.Parse(locations[0])
	if err != nil || ref.User != nil || ref.Opaque != "" {
		return
	}
	origin := resp.Request.URL
	dest := origin.ResolveReference(ref)
	if dest.Scheme != origin.Scheme || !strings.EqualFold(dest.Hostname(), origin.Hostname()) || port(dest) != port(origin) {
		return
	}
	// A double slash or a backslash can turn a path into another authority.
	if strings.HasPrefix(dest.Path, "//") || strings.Contains(dest.Path, "\\") {
		return
	}
	dest.Scheme, dest.Host = "", ""
	if dest.Path == "" {
		dest.Path = "/"
	}
	resp.Header.Set("Location", dest.String())
}

func port(u *url.URL) string {
	if p := u.Port(); p != "" {
		return p
	}
	if u.Scheme == "https" {
		return "443"
	}
	return "80"
}
