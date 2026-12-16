package modules

import (
	"fmt"
	"net"
	"net/url"
	"path"
	"strings"

	"golang.org/x/net/idna"
)

// SanitizeSeedURL turns one entry of a seed list into a canonical URL. Blank
// entries and "#" comments are returned as errors so callers can skip them;
// an entry without a scheme is taken to be https.
func SanitizeSeedURL(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", fmt.Errorf("empty URL")
	}
	if strings.HasPrefix(raw, "#") {
		return "", fmt.Errorf("comment")
	}
	if !strings.Contains(raw, "://") {
		raw = "https://" + raw
	}

	canonical, ok := CanonicalizeURL(raw)
	if !ok {
		return "", fmt.Errorf("invalid seed URL: %s", raw)
	}

	return canonical, nil
}

// CanonicalizeURL normalises an http or https URL so that equivalent spellings
// compare equal: lowercase scheme and host, the host in ASCII (punycode), no
// userinfo, fragment or default port, and a cleaned path ("/" if empty) that
// keeps any trailing slash. The query is left alone. It reports false for
// other schemes and for URLs it cannot parse.
func CanonicalizeURL(raw string) (string, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", false
	}

	u, err := url.Parse(raw)
	if err != nil {
		return "", false
	}

	u.Scheme = strings.ToLower(u.Scheme)
	if u.Scheme != "http" && u.Scheme != "https" {
		return "", false
	}

	if u.Host == "" {
		return "", false
	}

	u.User = nil
	u.Fragment = ""

	host := strings.ToLower(u.Hostname())
	asciiHost, err := idna.Lookup.ToASCII(host)
	if err != nil || asciiHost == "" {
		return "", false
	}

	port := u.Port()
	if (u.Scheme == "http" && port == "80") ||
		(u.Scheme == "https" && port == "443") {
		port = ""
	}

	if port != "" {
		u.Host = net.JoinHostPort(asciiHost, port)
	} else {
		u.Host = asciiHost
	}

	if u.Path == "" {
		u.Path = "/"
	} else {
		hadTrailingSlash := strings.HasSuffix(u.Path, "/")
		u.Path = path.Clean("/" + u.Path)
		if hadTrailingSlash && !strings.HasSuffix(u.Path, "/") {
			u.Path += "/"
		}
	}

	return u.String(), true
}

// ResolveAndCanonicalizeURL resolves a reference found in a page (an href,
// src and so on) against baseURL and canonicalises the result. Fragment-only
// references and schemes that name nothing to fetch (javascript:, mailto:,
// tel:, data:, blob:) report false.
func ResolveAndCanonicalizeURL(baseURL string, raw string) (string, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", false
	}

	lower := strings.ToLower(raw)
	if strings.HasPrefix(lower, "#") ||
		strings.HasPrefix(lower, "javascript:") ||
		strings.HasPrefix(lower, "mailto:") ||
		strings.HasPrefix(lower, "tel:") ||
		strings.HasPrefix(lower, "data:") ||
		strings.HasPrefix(lower, "blob:") {
		return "", false
	}

	base, err := url.Parse(baseURL)
	if err != nil {
		return "", false
	}

	ref, err := url.Parse(raw)
	if err != nil {
		return "", false
	}

	return CanonicalizeURL(base.ResolveReference(ref).String())
}
