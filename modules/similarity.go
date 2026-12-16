package modules

import (
	"net/url"
	"path"
	"regexp"
	"strings"
)

// versionTokenRe matches a bare version marker such as "3.7.1", optionally
// with a "v" prefix or a one-letter suffix ("3.7.1a"). Filename parts are
// split on dots first (see filenamePartsRe), so there it matches each numeric
// piece, or a "v34" token, on its own.
var versionTokenRe = regexp.MustCompile(`^v?\d+(\.\d+){0,3}[a-z]?$`)

// versionQueryParamRe matches common "which version of this asset" query
// parameter names.
var versionQueryParamRe = regexp.MustCompile(`(?i)^(v|ver|version|rev|release)$`)

// filenamePartsRe splits a filename stem on name/version separators,
// including dots, e.g. "jquery-3.7.1.min" -> ["jquery", "3", "7", "1", "min"].
var filenamePartsRe = regexp.MustCompile(`[.\-_]+`)

// similarityExtensions are the extensions SimilarityKey matches: JS, CSS and
// web fonts.
var similarityExtensions = map[string]bool{
	".js":    true,
	".css":   true,
	".woff":  true,
	".woff2": true,
	".ttf":   true,
	".otf":   true,
	".eot":   true,
}

// SimilarityKey returns a heuristic key for cross-URL, cross-host dedup of
// versioned static assets, e.g. a.example/jquery.js?v=2.1 and
// b.example/jquery.js?v=2.2 both produce "jquery.js". The key is the
// filename's non-version parts joined by "-" plus the extension, so
// jquery-3.7.1.min.js becomes "jquery-min.js". ok is false unless the URL
// carries an explicit version, so a shared name alone never matches.
func SimilarityKey(rawURL string) (string, bool) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return "", false
	}

	base := path.Base(u.Path)
	ext := strings.ToLower(path.Ext(base))
	if !similarityExtensions[ext] {
		return "", false
	}

	stem := strings.ToLower(strings.TrimSuffix(base, path.Ext(base)))

	versionFound := false

	var kept []string
	for _, part := range filenamePartsRe.Split(stem, -1) {
		if part == "" {
			continue
		}
		if versionTokenRe.MatchString(part) {
			versionFound = true
			continue
		}
		kept = append(kept, part)
	}

	if len(kept) == 0 {
		return "", false
	}

	// The version can also be a path segment (/3.7.1/jquery.js) or a query
	// parameter: a version-like name (?v=, or a bare ?3.7.1) counts whatever
	// its value.
	for _, seg := range strings.Split(u.Path, "/") {
		if versionTokenRe.MatchString(seg) {
			versionFound = true
		}
	}

	for key, values := range u.Query() {
		versionLikeKey := versionQueryParamRe.MatchString(key) || versionTokenRe.MatchString(key)
		if !versionLikeKey {
			continue
		}
		versionFound = true
		for _, v := range values {
			if versionTokenRe.MatchString(strings.TrimSpace(v)) {
				versionFound = true
			}
		}
	}

	if !versionFound {
		return "", false
	}

	return strings.Join(kept, "-") + ext, true
}

// IsFontContentType reports whether contentType names a web font.
func IsFontContentType(contentType string) bool {
	contentType = strings.ToLower(contentType)
	return strings.HasPrefix(contentType, "font/") ||
		strings.Contains(contentType, "font-woff") ||
		strings.Contains(contentType, "x-font") ||
		strings.Contains(contentType, "vnd.ms-fontobject")
}

// IsSimilarityEligibleContentType reports whether contentType is one
// SimilarityKey applies to.
func IsSimilarityEligibleContentType(contentType string) bool {
	return IsJavaScriptContentType(contentType) || IsCSSContentType(contentType) || IsFontContentType(contentType)
}

// IsCacheableContentType reports whether contentType may be stored in the
// FetchCache, which is checked before fetching: everything except HTML.
func IsCacheableContentType(contentType string) bool {
	return !looksLikeHTML(contentType)
}
