package modules

import (
	"net/url"
	"regexp"
	"strconv"
	"strings"
)

// Pre-fetch evidence about a candidate (a discovered URL not yet fetched): what
// its URL declares and what the referencing markup declared. Goal filtering
// uses it to skip images too small to matter.

// A pixel size in the path, e.g. "/thumb/.../20px-Foo.png" or "/icons/16px/".
// Anchored on a delimiter so the digits are not the tail of a hash.
var dimensionPathPattern = regexp.MustCompile(`(?i)(?:^|[/_-])(\d{1,4})px[-_./]`)

// A WIDTHxHEIGHT path segment, as image CDNs name renditions ("/480x270/").
// Matched per segment because adjacent pairs share a delimiter and RE2 has no
// lookahead. Bare numeric segments are not matched: they are as often ids or
// years as widths.
var dimensionPairPattern = regexp.MustCompile(`^(\d{1,4})x(\d{1,4})$`)

// Query keys that name a size. Abbreviations ("w", "h", "s") are excluded
// because they collide with session ids and signatures.
var dimensionQueryKeys = []string{"width", "height", "size"}

// Bounds on a plausible pixel count; larger values are likely ids or
// timestamps.
const (
	minPlausibleDimensionPx = 1
	maxPlausibleDimensionPx = 8192
)

// minUsefulImagePx is the declared size below which an image is an icon,
// spacer or tracking pixel. Size, not byte count, so it can be judged before
// the fetch.
const minUsefulImagePx = 24

// dimensionHintPx returns the largest pixel dimension the URL declares; the
// largest is the conservative choice for a rule that drops images below a
// floor.
func dimensionHintPx(rawURL string) (int, bool) {
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return 0, false
	}

	best := 0
	consider := func(raw string) {
		value, err := strconv.Atoi(raw)
		if err != nil ||
			value < minPlausibleDimensionPx || value > maxPlausibleDimensionPx {
			return
		}
		if value > best {
			best = value
		}
	}

	for _, match := range dimensionPathPattern.FindAllStringSubmatch(parsed.Path, -1) {
		consider(match[1])
	}

	// A WxH pair contributes its smaller dimension (a 900x12 divider is still
	// tiny), which then competes with other hints.
	for _, segment := range strings.Split(parsed.Path, "/") {
		match := dimensionPairPattern.FindStringSubmatch(segment)
		if match == nil {
			continue
		}
		width, wErr := strconv.Atoi(match[1])
		height, hErr := strconv.Atoi(match[2])
		if wErr != nil || hErr != nil {
			continue
		}
		if height < width {
			width = height
		}
		consider(strconv.Itoa(width))
	}

	query := parsed.Query()
	for _, key := range dimensionQueryKeys {
		for _, value := range query[key] {
			consider(value)
		}
	}

	return best, best > 0
}

// declaredImagePx returns the smaller of the width and height attributes on
// the referencing element, or whichever one is set.
func declaredImagePx(candidate FetchCandidate) (int, bool) {
	width, height := candidate.WidthAttr, candidate.HeightAttr
	switch {
	case width > 0 && height > 0:
		if width < height {
			return width, true
		}
		return height, true
	case width > 0:
		return width, true
	case height > 0:
		return height, true
	default:
		return 0, false
	}
}

// isTinyImage reports whether a candidate is an image declared too small to
// carry visible content, by markup attributes first, then the URL. Without
// either it is not tiny.
func isTinyImage(candidate FetchCandidate) bool {
	if candidate.Kind != CandidateImage {
		return false
	}

	if px, ok := declaredImagePx(candidate); ok {
		return px < minUsefulImagePx
	}
	if px, ok := dimensionHintPx(candidate.URL); ok {
		return px < minUsefulImagePx
	}
	return false
}

// parseDimensionAttr reads an HTML length attribute ("100" or "100px") as a
// pixel count; percentages and implausible values give 0.
func parseDimensionAttr(raw string) int {
	raw = strings.TrimSpace(strings.ToLower(raw))
	if raw == "" || strings.HasSuffix(raw, "%") {
		return 0
	}
	raw = strings.TrimSuffix(raw, "px")

	value, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil || value < minPlausibleDimensionPx || value > maxPlausibleDimensionPx {
		return 0
	}
	return value
}
