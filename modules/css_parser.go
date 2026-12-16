package modules

import (
	"net/url"
	"path"
	"regexp"
	"strings"
)

var cssURLRe = regexp.MustCompile(`(?is)url\(\s*(?:"([^"]*)"|'([^']*)'|([^)'"\s]+))\s*\)`)
var cssImportRe = regexp.MustCompile(`(?is)@import\s+(?:url\(\s*)?(?:"([^"]+)"|'([^']+)'|([^)'"\s;]+))`)
var cssFontFaceRe = regexp.MustCompile(`(?is)@font-face\s*\{[^}]*\}`)

// IsCSSContentType reports whether a Content-Type header names a stylesheet.
func IsCSSContentType(contentType string) bool {
	contentType = strings.ToLower(contentType)
	return strings.Contains(contentType, "text/css")
}

// ExtractCSSCandidates finds the URLs a stylesheet references. baseURL (the
// stylesheet's URL) resolves relative references; pageURL becomes the
// candidates' InitiatorURL. They differ for off-site stylesheets, and using
// baseURL for both would make a third-party CDN's assets look first-party to
// the ad/tracker policy.
func ExtractCSSCandidates(baseURL string, pageURL string, cssText string) []FetchCandidate {
	cssText = stripCSSComments(cssText)

	var candidates []FetchCandidate
	seen := make(map[string]struct{})

	add := func(raw string, source string, kind CandidateKind) {
		raw = strings.TrimSpace(raw)
		// url(#id) points into the document (an SVG filter or clip path);
		// resolved, it would name the stylesheet itself.
		if raw == "" || strings.HasPrefix(raw, "#") {
			return
		}

		resolved := resolveCSSURL(baseURL, raw)
		if resolved == "" {
			return
		}

		if _, ok := seen[resolved]; ok {
			return
		}
		seen[resolved] = struct{}{}

		if kind == "" {
			kind = inferCSSCandidateKind(resolved)
		}
		candidates = append(candidates, FetchCandidate{
			URL:          resolved,
			Kind:         kind,
			Source:       source,
			InitiatorURL: pageURL,
		})
	}

	// An @import is a stylesheet whatever its URL looks like (e.g. Google
	// Fonts' css2?family=...).
	for _, match := range cssImportRe.FindAllStringSubmatch(cssText, -1) {
		add(firstNonEmpty(match[1], match[2], match[3]), "css:@import", CandidateStylesheet)
	}

	// A url() with no telling extension takes its kind from context: a font
	// inside @font-face, an image elsewhere. Otherwise it would be
	// CandidateOther, which nothing fetches.
	fontFaces := cssFontFaceRe.FindAllStringIndex(cssText, -1)
	inFontFace := func(at int) bool {
		for _, span := range fontFaces {
			if at >= span[0] && at < span[1] {
				return true
			}
		}
		return false
	}
	for _, match := range cssURLRe.FindAllStringSubmatchIndex(cssText, -1) {
		raw := ""
		for g := 1; g <= 3; g++ {
			if match[2*g] >= 0 && raw == "" {
				raw = cssText[match[2*g]:match[2*g+1]]
			}
		}
		kind := CandidateKind("")
		if inferCSSCandidateKind(resolveCSSURL(baseURL, strings.TrimSpace(raw))) == CandidateOther {
			kind = CandidateImage
			if inFontFace(match[0]) {
				kind = CandidateFont
			}
		}
		add(raw, "css:url", kind)
	}

	return candidates
}

func stripCSSComments(css string) string {
	re := regexp.MustCompile(`(?s)/\*.*?\*/`)
	return re.ReplaceAllString(css, "")
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}

func resolveCSSURL(baseURL string, raw string) string {
	resolved, ok := ResolveAndCanonicalizeURL(baseURL, raw)
	if !ok {
		return ""
	}
	return resolved
}

func inferCSSCandidateKind(rawURL string) CandidateKind {
	u, err := url.Parse(rawURL)
	if err != nil {
		return CandidateOther
	}

	ext := strings.ToLower(path.Ext(u.Path))

	switch ext {
	case ".css":
		return CandidateStylesheet
	case ".woff", ".woff2", ".ttf", ".otf", ".eot":
		return CandidateFont
	case ".png", ".jpg", ".jpeg", ".gif", ".webp", ".avif", ".svg":
		return CandidateImage
	default:
		return CandidateOther
	}
}
