package modules

import (
	"encoding/json"
	"regexp"
	"sort"
	"strings"
	"unicode/utf8"

	"golang.org/x/net/html"
	"golang.org/x/net/html/charset"
	"leapfrog/modules/jsengine"
)

// CandidateKind says how a page uses a discovered URL. It decides whether the
// URL is crawled as a page, fetched as a resource, or skipped (CandidateOther;
// see DecideFetch).
type CandidateKind string

const (
	CandidateLink       CandidateKind = "link"
	CandidateScript     CandidateKind = "script"
	CandidateStylesheet CandidateKind = "stylesheet"
	CandidateFont       CandidateKind = "font"
	CandidateImage      CandidateKind = "image"
	CandidateFrame      CandidateKind = "frame"
	CandidateMedia      CandidateKind = "media"
	CandidateSubtitle   CandidateKind = "subtitle"
	CandidateForm       CandidateKind = "form"
	CandidateOther      CandidateKind = "other"
	CandidatePage       CandidateKind = "page"
)

// FetchCandidate is a discovered URL plus the context it was discovered in.
// Source names where the URL was found, such as "img[srcset]" or
// "css:@import". InitiatorURL and Depth are advisory: empty or zero means
// unknown.
type FetchCandidate struct {
	URL    string
	Kind   CandidateKind
	Source string

	// InitiatorURL is the page that led to this candidate, never the
	// sub-resource containing it (for a stylesheet's url(), the page that
	// linked the stylesheet), so a CDN stylesheet's own assets don't look
	// first-party. IsAdOrTracker uses it to tell a third-party beacon from a
	// first-party path that merely matches an ad pattern.
	InitiatorURL string

	// Depth is the discovering page's depth in link hops from its seed (0 for
	// the seed's own page).
	Depth int

	// WidthAttr and HeightAttr are the pixel dimensions declared on the
	// referencing element, 0 when absent or not a pixel count.
	WidthAttr  int
	HeightAttr int

	// Lazy is set when the page marks the resource as not needed for the
	// initial view (e.g. loading="lazy").
	Lazy bool
}

// ParseHTMLForCandidates returns the URLs an HTML page references, without
// duplicates, mostly in document order. url() references from the page's own
// CSS and media URLs found by a text scan come last.
func ParseHTMLForCandidates(pageURL string, htmlBody string) []FetchCandidate {
	doc, err := html.Parse(strings.NewReader(htmlBody))
	if err != nil {
		return nil
	}

	var candidates []FetchCandidate
	// url() references in the page's own CSS go last; see inlineCSSCandidates.
	var inlineCSSRefs []FetchCandidate

	var walk func(*html.Node)
	walk = func(n *html.Node) {
		if n.Type == html.ElementNode {
			candidates = append(candidates, candidatesFromNode(pageURL, n)...)
			imports, refs := inlineCSSCandidates(pageURL, n)
			candidates = append(candidates, imports...)
			inlineCSSRefs = append(inlineCSSRefs, refs...)
		}

		for child := n.FirstChild; child != nil; child = child.NextSibling {
			walk(child)
		}
	}

	walk(doc)
	candidates = append(candidates, inlineCSSRefs...)

	// Frameworks that hydrate <video>/<audio> client-side (e.g. React Server
	// Components) may leave the element without a src, the URL appearing only
	// in an inline JSON payload, so fall back to a text scan.
	candidates = append(candidates, ExtractEmbeddedMediaCandidates(pageURL, htmlBody)...)

	return dedupeFetchCandidates(candidates)
}

var embeddedMediaURLPattern = regexp.MustCompile(
	`https?://[^\s"'<>\\]+\.(?:mp4|m4v|mov|webm|mkv|mp3|m4a|aac|wav|ogg|oga|flac|m3u8|mpd)(?:\?[^\s"'<>\\]*)?`,
)

// ExtractEmbeddedMediaCandidates finds media URLs anywhere in the raw page
// markup, independent of DOM structure.
func ExtractEmbeddedMediaCandidates(pageURL string, htmlBody string) []FetchCandidate {
	var out []FetchCandidate

	for _, raw := range embeddedMediaURLPattern.FindAllString(htmlBody, -1) {
		raw = strings.TrimRight(raw, ".,)]}")

		resolved, ok := resolveHTMLURL(pageURL, raw)
		if !ok {
			continue
		}

		out = append(out, FetchCandidate{
			URL:          resolved,
			Kind:         CandidateMedia,
			Source:       "text-scan",
			InitiatorURL: pageURL,
		})
	}

	return out
}

// inlineCSSCandidates returns the URLs referenced by a <style> element's text
// or an element's style attribute. @imports keep their document position;
// url() references (fonts, backgrounds) are returned separately for the caller
// to put last. Inlined @font-face rules near the top of <head> can name many
// font slices, which would otherwise take all of the page's first-lane slots
// ahead of its stylesheets and scripts. (A page's first few resources are
// fetched ahead of other queued work; see lane and routePageCandidates.)
func inlineCSSCandidates(pageURL string, n *html.Node) (imports, refs []FetchCandidate) {
	add := func(css string, source string) {
		for _, c := range ExtractCSSCandidates(pageURL, pageURL, css) {
			isImport := c.Source == "css:@import"
			c.Source = source + strings.TrimPrefix(c.Source, "css")
			if isImport {
				imports = append(imports, c)
			} else {
				refs = append(refs, c)
			}
		}
	}

	if strings.EqualFold(n.Data, "style") {
		var css strings.Builder
		for child := n.FirstChild; child != nil; child = child.NextSibling {
			if child.Type == html.TextNode {
				css.WriteString(child.Data)
			}
		}
		add(css.String(), "style")
	}
	if style := getAttr(n, "style"); strings.Contains(style, "url(") {
		add(style, "[style]")
	}
	return imports, refs
}

func candidatesFromNode(pageURL string, n *html.Node) []FetchCandidate {
	var out []FetchCandidate

	switch strings.ToLower(n.Data) {
	case "a":
		out = appendURLAttr(out, pageURL, n, "href", CandidateLink, "a[href]")

	case "script":
		out = appendURLAttr(out, pageURL, n, "src", CandidateScript, "script[src]")
		// An inline module's imports are fetched, but the module itself is not
		// run (ExtractScriptsFromHTML skips modules).
		out = append(out, inlineModuleCandidates(pageURL, n)...)

	case "link":
		rel := strings.ToLower(getAttr(n, "rel"))
		typ := getAttr(n, "type")
		kind := CandidateOther
		source := "link[href]"

		if strings.Contains(rel, "stylesheet") {
			kind = CandidateStylesheet
			source = "link[rel=stylesheet][href]"
		} else if strings.Contains(rel, "icon") {
			// "icon", "shortcut icon", "apple-touch-icon", "mask-icon": icons
			// a browser fetches for the tab, bookmarks or home screen.
			kind = CandidateImage
			source = "link[rel=icon][href]"
		} else if isFeedAlternateLink(rel, typ) {
			// An RSS/Atom discovery link: crawl it as a page, since feeds
			// often name article and image URLs the HTML never links to.
			kind = CandidateLink
			source = "link[rel=alternate][feed]"
		} else if strings.Contains(rel, "modulepreload") {
			// A module chunk the page will import, as real as a <script src>.
			kind = CandidateScript
			source = "link[rel=modulepreload][href]"
		} else if strings.Contains(rel, "preload") {
			// preload names a real resource whose kind is given by `as`;
			// other `as` values (or none) stay CandidateOther.
			switch strings.ToLower(getAttr(n, "as")) {
			case "script":
				kind = CandidateScript
				source = "link[rel=preload][as=script][href]"
			case "style":
				kind = CandidateStylesheet
				source = "link[rel=preload][as=style][href]"
			case "font":
				kind = CandidateFont
				source = "link[rel=preload][as=font][href]"
			case "image":
				kind = CandidateImage
				source = "link[rel=preload][as=image][href]"
				// A responsive preload may name its image only by
				// imagesrcset; Chrome preloads the candidate it would pick.
				out = appendSrcset(out, pageURL, n, "imagesrcset", CandidateImage, "link[rel=preload][as=image][imagesrcset]")
				if mediaQueryListMatches(getAttr(n, "media")) {
					pick := pickFromSrcset(getAttr(n, "imagesrcset"), getAttr(n, "imagesizes"), getAttr(n, "href"))
					out = appendImagePick(out, pageURL, n, pick, "link[rel=preload][imagesrcset] chrome pick", false)
				}
			}
		}

		out = appendURLAttr(out, pageURL, n, "href", kind, source)

	case "astro-island":
		// An Astro island hydrates by importing these modules, which nothing
		// else on the page names.
		for _, attr := range []string{"component-url", "renderer-url", "before-hydration-url"} {
			out = appendURLAttr(out, pageURL, n, attr, CandidateScript, "astro-island["+attr+"]")
		}

	case "img":
		out = appendURLAttr(out, pageURL, n, "src", CandidateImage, "img[src]")
		out = appendSrcset(out, pageURL, n, "srcset", CandidateImage, "img[srcset]")
		out = appendLazyImageAttrs(out, pageURL, n, "img")
		pick, source, lazy := chromeImagePick(n)
		out = appendImagePick(out, pageURL, n, pick, source, lazy)

	case "source":
		// Inside <video>/<audio> a <source> is a media alternate; otherwise
		// (e.g. in <picture>) a responsive image alternate.
		if parentIs(n, "video", "audio") {
			out = appendURLAttr(out, pageURL, n, "src", CandidateMedia, "source[src]")
		} else {
			out = appendURLAttr(out, pageURL, n, "src", CandidateImage, "source[src]")
			out = appendSrcset(out, pageURL, n, "srcset", CandidateImage, "source[srcset]")
			out = appendLazyImageAttrs(out, pageURL, n, "source")
		}

	case "iframe", "frame":
		out = appendURLAttr(out, pageURL, n, "src", CandidateFrame, n.Data+"[src]")

	case "video", "audio":
		out = appendURLAttr(out, pageURL, n, "src", CandidateMedia, n.Data+"[src]")
		out = appendURLAttr(out, pageURL, n, "poster", CandidateImage, n.Data+"[poster]")

	case "track":
		out = appendURLAttr(out, pageURL, n, "src", CandidateSubtitle, "track[src]")

	case "use", "image":
		// An inline SVG's <use href="icons.svg#menu"> (an icon sprite) and
		// <image href> load an external file. getAttr matches SVG 1.1's
		// xlink:href too, as the parser files it as href in the xlink
		// namespace; a bare "#id" points into this page and is skipped.
		if n.Namespace == "svg" {
			out = appendURLAttr(out, pageURL, n, "href", CandidateImage, "svg "+n.Data+"[href]")
		}

	case "form":
		out = appendURLAttr(out, pageURL, n, "action", CandidateForm, "form[action]")
	}

	return appendDataImageAttrs(out, pageURL, n)
}

// srcsetValue matches a srcset: comma-separated URLs, each with at most one
// width, density or height descriptor (so "photo.jpg is here" does not match).
var srcsetValue = regexp.MustCompile(`^\s*[^\s,]+(?:\s+\d+(?:\.\d+)?[wxh])?\s*(?:,\s*[^\s,]+(?:\s+\d+(?:\.\d+)?[wxh])?\s*)*$`)

// imageURLValue matches a single image URL ending in an image extension, with
// an optional query or fragment.
var imageURLValue = regexp.MustCompile(`(?i)^[^\s"'<>(){}]+\.(?:jpe?g|png|gif|webp|avif|svg)(?:[?#][^\s"'<>]*)?$`)

// appendDataImageAttrs adds, for any element, each data- attribute whose value
// is an image URL, a srcset of them, or a CSS url() of one, as a lazy image
// candidate. This covers site-specific lazy-load attributes (data-desktop,
// <div data-src> backgrounds) that appendLazyImageAttrs does not know; other
// data- values (JSON, links, tokens) are ignored.
func appendDataImageAttrs(out []FetchCandidate, pageURL string, n *html.Node) []FetchCandidate {
	tag := strings.ToLower(n.Data)
	if tag == "script" || tag == "template" {
		return out
	}
	for _, attr := range n.Attr {
		key := strings.ToLower(attr.Key)
		if !strings.HasPrefix(key, "data-") {
			continue
		}
		value := strings.TrimSpace(attr.Val)
		if value == "" {
			continue
		}
		var raw string
		switch {
		case strings.Contains(value, "url("):
			if m := cssURLRe.FindStringSubmatch(value); m != nil {
				raw = firstNonEmpty(m[1], m[2], m[3])
			}
		case strings.Contains(value, ","), strings.Contains(value, " "):
			if srcsetValue.MatchString(value) {
				raw = firstSrcsetURL(value)
			}
		default:
			raw = value
		}
		if raw == "" || !imageURLValue.MatchString(raw) {
			continue
		}
		resolved, ok := resolveHTMLURL(pageURL, raw)
		if !ok {
			continue
		}
		out = append(out, FetchCandidate{
			URL:          resolved,
			Kind:         CandidateImage,
			Source:       tag + "[" + key + "]",
			InitiatorURL: pageURL,
			Lazy:         true,
		})
	}
	return out
}

// inlineModuleCandidates returns what an inline <script type="module">
// imports, and the URLs an import map names. External modules' imports are
// followed elsewhere (ExtractJSModuleCandidates).
func inlineModuleCandidates(pageURL string, n *html.Node) []FetchCandidate {
	if getAttr(n, "src") != "" {
		return nil
	}
	switch strings.ToLower(getAttr(n, "type")) {
	case "module":
		out := ExtractJSModuleCandidates(pageURL, pageURL, scriptText(n))
		for i := range out {
			out[i].Source = "script[type=module]:import"
		}
		return out
	case "importmap":
		var importMap struct {
			Imports map[string]string            `json:"imports"`
			Scopes  map[string]map[string]string `json:"scopes"`
		}
		if json.Unmarshal([]byte(scriptText(n)), &importMap) != nil {
			return nil
		}
		targets := make([]string, 0, len(importMap.Imports))
		for _, target := range importMap.Imports {
			targets = append(targets, target)
		}
		for _, scope := range importMap.Scopes {
			for _, target := range scope {
				targets = append(targets, target)
			}
		}
		sort.Strings(targets)
		var out []FetchCandidate
		for _, target := range targets {
			// A target ending in "/" maps a whole prefix, not one module.
			if target == "" || strings.HasSuffix(target, "/") {
				continue
			}
			if resolved, ok := resolveHTMLURL(pageURL, target); ok {
				out = append(out, FetchCandidate{
					URL:          resolved,
					Kind:         CandidateScript,
					Source:       "script[type=importmap]",
					InitiatorURL: pageURL,
				})
			}
		}
		return out
	}
	return nil
}

func appendURLAttr(
	out []FetchCandidate,
	pageURL string,
	n *html.Node,
	attrName string,
	kind CandidateKind,
	source string,
) []FetchCandidate {
	raw := getAttr(n, attrName)
	if raw == "" {
		return out
	}

	resolved, ok := resolveHTMLURL(pageURL, raw)
	if !ok {
		return out
	}

	return append(out, FetchCandidate{
		URL:          resolved,
		Kind:         kind,
		Source:       source,
		InitiatorURL: pageURL,
		WidthAttr:    parseDimensionAttr(getAttr(n, "width")),
		HeightAttr:   parseDimensionAttr(getAttr(n, "height")),
		Lazy:         strings.EqualFold(strings.TrimSpace(getAttr(n, "loading")), "lazy"),
	})
}

func appendSrcset(
	out []FetchCandidate,
	pageURL string,
	n *html.Node,
	attrName string,
	kind CandidateKind,
	source string,
) []FetchCandidate {
	raw := getAttr(n, attrName)
	if raw == "" {
		return out
	}

	// Only the first candidate (usually the smallest) is added here; callers
	// add the one Chrome would choose with appendImagePick.
	first := firstSrcsetURL(raw)
	if first == "" {
		return out
	}

	resolved, ok := resolveHTMLURL(pageURL, first)
	if !ok {
		return out
	}

	out = append(out, FetchCandidate{
		URL:          resolved,
		Kind:         kind,
		Source:       source,
		InitiatorURL: pageURL,
		WidthAttr:    parseDimensionAttr(getAttr(n, "width")),
		HeightAttr:   parseDimensionAttr(getAttr(n, "height")),
		Lazy:         strings.EqualFold(strings.TrimSpace(getAttr(n, "loading")), "lazy"),
	})

	return out
}

// appendImagePick adds the image Chrome would fetch for element n (see
// chromeImagePick), raw as written in the markup; "" adds nothing.
func appendImagePick(out []FetchCandidate, pageURL string, n *html.Node, raw, source string, lazy bool) []FetchCandidate {
	if raw == "" {
		return out
	}
	resolved, ok := resolveHTMLURL(pageURL, raw)
	if !ok {
		return out
	}
	return append(out, FetchCandidate{
		URL:          resolved,
		Kind:         CandidateImage,
		Source:       source,
		InitiatorURL: pageURL,
		WidthAttr:    parseDimensionAttr(getAttr(n, "width")),
		HeightAttr:   parseDimensionAttr(getAttr(n, "height")),
		Lazy:         lazy || strings.EqualFold(strings.TrimSpace(getAttr(n, "loading")), "lazy"),
	})
}

// Lazy-loading libraries (lazysizes, lozad, vanilla-lazyload, jQuery lazyload)
// copy an image's real URL from a data- attribute into src once it scrolls into
// view. The JS stubs have no DOM for those loaders to query, so the attributes
// are read statically.
var (
	lazyImageURLAttrs    = []string{"data-src", "data-lazy-src", "data-original", "data-full-src"}
	lazyImageSrcsetAttrs = []string{"data-srcset", "data-lazy-srcset", "data-original-set"}
)

// appendLazyImageAttrs adds the lazy-load data- attributes of an <img> or
// <picture> <source> as image candidates, srcset-style ones via appendSrcset.
func appendLazyImageAttrs(out []FetchCandidate, pageURL string, n *html.Node, tag string) []FetchCandidate {
	before := len(out)
	for _, attr := range lazyImageURLAttrs {
		out = appendURLAttr(out, pageURL, n, attr, CandidateImage, tag+"["+attr+"]")
	}
	for _, attr := range lazyImageSrcsetAttrs {
		out = appendSrcset(out, pageURL, n, attr, CandidateImage, tag+"["+attr+"]")
	}
	// A data- URL is lazy by construction, whatever the loading attribute says.
	for i := before; i < len(out); i++ {
		out[i].Lazy = true
	}
	return out
}

// firstSrcsetURL returns the URL of a srcset's first candidate, parsed per the
// HTML spec rather than by splitting on "," since URLs may contain commas
// (e.g. CDN transforms like im=Resize,width=480): skip leading whitespace and
// commas, take up to the next whitespace, and drop trailing commas.
func firstSrcsetURL(raw string) string {
	const asciiWhitespace = " \t\n\r\f"
	s := strings.TrimLeft(raw, asciiWhitespace+",")
	if end := strings.IndexAny(s, asciiWhitespace); end >= 0 {
		s = s[:end]
	}
	return strings.TrimRight(s, ",")
}

func parentIs(n *html.Node, tags ...string) bool {
	if n.Parent == nil {
		return false
	}

	parentData := strings.ToLower(n.Parent.Data)
	for _, tag := range tags {
		if parentData == tag {
			return true
		}
	}

	return false
}

func getAttr(n *html.Node, key string) string {
	for _, attr := range n.Attr {
		if strings.EqualFold(attr.Key, key) {
			return strings.TrimSpace(attr.Val)
		}
	}

	return ""
}

func hasAttr(n *html.Node, key string) bool {
	for _, attr := range n.Attr {
		if strings.EqualFold(attr.Key, key) {
			return true
		}
	}

	return false
}

func resolveHTMLURL(pageURL string, raw string) (string, bool) {
	return ResolveAndCanonicalizeURL(pageURL, raw)
}

// dedupeFetchCandidates keeps the first candidate for each kind and URL, so a
// URL referenced as two kinds (say, a link and an image) is kept once per kind.
func dedupeFetchCandidates(in []FetchCandidate) []FetchCandidate {
	seen := make(map[string]bool)
	var out []FetchCandidate

	for _, c := range in {
		key := string(c.Kind) + "|" + c.URL
		if seen[key] {
			continue
		}

		seen[key] = true
		out = append(out, c)
	}

	return out
}

// ExtractScriptsFromHTML returns the page's classic scripts, external and
// inline, in document order, for the JS engine to run. Modules and
// non-JavaScript types (JSON data, templates) are skipped.
func ExtractScriptsFromHTML(pageURL string, htmlBody string) []jsengine.Script {
	var scripts []jsengine.Script

	doc, err := html.Parse(strings.NewReader(htmlBody))
	if err != nil {
		return scripts
	}

	// Inline scripts use the page's encoding, which matters only when it is
	// not UTF-8 (see jsengine.SourceText).
	pageCharset := ""
	if !utf8.ValidString(htmlBody) {
		_, pageCharset, _ = charset.DetermineEncoding([]byte(htmlBody[:min(len(htmlBody), 1024)]), "")
	}

	var walk func(*html.Node)
	walk = func(n *html.Node) {
		if n.Type == html.ElementNode && strings.EqualFold(n.Data, "script") {

			scriptType := strings.ToLower(strings.TrimSpace(getAttr(n, "type")))

			if scriptType != "" &&
				scriptType != "text/javascript" &&
				scriptType != "application/javascript" &&
				scriptType != "application/ecmascript" &&
				scriptType != "text/ecmascript" {
				return
			}

			if scriptType == "module" {
				return // ignore module scripts for now
			}
			src := getAttr(n, "src")
			// defer is a boolean attribute: presence alone means true.
			deferAttr := hasAttr(n, "defer")
			attrs := make(map[string]string, len(n.Attr))
			for _, attr := range n.Attr {
				attrs[strings.ToLower(attr.Key)] = attr.Val
			}

			if src != "" {
				resolved, _ := resolveHTMLURL(pageURL, src)
				if resolved != "" {
					scripts = append(scripts, jsengine.Script{
						Kind:      jsengine.ExternalScript,
						PageURL:   pageURL,
						ScriptURL: resolved,
						Source:    "",
						Defer:     deferAttr,
						Attrs:     attrs,
					})
				}
			} else {
				source := scriptText(n)
				if strings.TrimSpace(source) != "" {
					scripts = append(scripts, jsengine.Script{
						Kind:    jsengine.InlineScript,
						PageURL: pageURL,
						Source:  source,
						Charset: pageCharset,
						// No effect on inline scripts; recorded as written.
						Defer: deferAttr,
						Attrs: attrs,
					})
				}
			}
		}

		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}

	walk(doc)
	return scripts
}

func scriptText(n *html.Node) string {
	var b strings.Builder

	for c := n.FirstChild; c != nil; c = c.NextSibling {
		if c.Type == html.TextNode {
			b.WriteString(c.Data)
		}
	}

	return b.String()
}
