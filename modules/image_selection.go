package modules

import (
	"math"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"leapfrog/modules/jsengine"

	"golang.org/x/net/html"
)

// This file reproduces Chrome's choice of image for an <img> as its preload
// scanner (which starts fetches while the HTML is still being parsed) makes
// it: from the markup and the screen alone (jsengine.ViewportWidth etc.),
// before layout.
//
// In a <picture>, the first <source> before the <img> whose media matches and
// whose type Chrome decodes wins, else the <img>'s own srcset and src. Within
// a srcset, the candidate whose density best fits the device pixel ratio
// wins. appendSrcset fetches each srcset's first candidate, which is often not
// Chrome's pick, so the pick is fetched alongside it.

// chromeImagePick returns the markup URL of the image Chrome fetches for img,
// a label for where it came from, and whether it came from a lazy-loading
// data- attribute. It returns "" when there is no srcset to choose from
// (img's src is fetched already).
func chromeImagePick(img *html.Node) (raw, source string, lazy bool) {
	if picture := img.Parent; picture != nil && strings.EqualFold(picture.Data, "picture") {
		for s := picture.FirstChild; s != nil && s != img; s = s.NextSibling {
			if s.Type != html.ElementNode || !strings.EqualFold(s.Data, "source") {
				continue
			}
			srcset, fromData := responsiveSrcset(s)
			if srcset == "" || !mediaQueryListMatches(getAttr(s, "media")) || !chromeDecodes(getAttr(s, "type")) {
				continue
			}
			if raw = pickFromSrcset(srcset, responsiveSizes(s), ""); raw != "" {
				return raw, "picture>source[srcset] chrome pick", fromData
			}
		}
	}
	srcset, fromData := responsiveSrcset(img)
	if srcset == "" {
		return "", "", false
	}
	src := getAttr(img, "src")
	if fromData {
		for _, attr := range lazyImageURLAttrs {
			if v := getAttr(img, attr); v != "" {
				src = v
				break
			}
		}
	}
	return pickFromSrcset(srcset, responsiveSizes(img), src), "img[srcset] chrome pick", fromData
}

// responsiveSrcset is an element's srcset, or the lazy-loading data- srcset a
// library will copy into it; the bool reports the latter.
func responsiveSrcset(n *html.Node) (string, bool) {
	if v := getAttr(n, "srcset"); v != "" {
		return v, false
	}
	for _, attr := range lazyImageSrcsetAttrs {
		if v := getAttr(n, attr); v != "" {
			return v, true
		}
	}
	return "", false
}

// responsiveSizes is an element's sizes, or lazysizes' data-sizes.
func responsiveSizes(n *html.Node) string {
	if v := getAttr(n, "sizes"); v != "" {
		return v
	}
	return getAttr(n, "data-sizes")
}

// chromeDecodes reports whether Chrome decodes images of a <source>'s type,
// which it needs to choose that source. No type is any image.
func chromeDecodes(typ string) bool {
	typ, _, _ = strings.Cut(strings.ToLower(strings.TrimSpace(typ)), ";")
	switch strings.TrimSpace(typ) {
	case "", "image/jpeg", "image/jpg", "image/pjpeg", "image/png", "image/apng", "image/gif",
		"image/webp", "image/avif", "image/svg+xml", "image/bmp", "image/x-ms-bmp",
		"image/x-icon", "image/vnd.microsoft.icon", "image/x-xbitmap":
		return true
	}
	return false
}

// srcsetCandidate is one image candidate of a srcset.
type srcsetCandidate struct {
	URL        string
	Width      float64 // the w descriptor; 0 when there is none
	Density    float64 // the x descriptor, when HasDensity
	HasDensity bool
}

var (
	srcsetIntegerRe = regexp.MustCompile(`^[0-9]+$`)
	srcsetFloatRe   = regexp.MustCompile(`^-?(?:[0-9]+(?:\.[0-9]+)?|\.[0-9]+)(?:[eE][+-]?[0-9]+)?$`)
)

const htmlWhitespace = " \t\n\r\f"

// parseSrcset is the HTML spec's "parse a srcset attribute": a URL runs to
// the next whitespace, so it may contain commas, and loses the commas it ends
// with; its descriptors run to the next comma outside parentheses. A candidate
// whose descriptors don't parse is dropped, as the spec drops it.
func parseSrcset(raw string) []srcsetCandidate {
	var out []srcsetCandidate
	s := raw
	for {
		s = strings.TrimLeft(s, htmlWhitespace+",")
		if s == "" {
			return out
		}
		end := strings.IndexAny(s, htmlWhitespace)
		if end < 0 {
			end = len(s)
		}
		url, rest := s[:end], s[end:]
		var descriptors []string
		if strings.HasSuffix(url, ",") {
			url = strings.TrimRight(url, ",")
		} else {
			descriptors, rest = srcsetDescriptors(rest)
		}
		s = rest
		if c, ok := srcsetCandidateFrom(url, descriptors); ok {
			out = append(out, c)
		}
	}
}

// srcsetDescriptors splits a candidate's descriptors on whitespace, up to the
// comma that ends the candidate, and returns them with what follows it.
func srcsetDescriptors(s string) ([]string, string) {
	var tokens []string
	var cur strings.Builder
	flush := func() {
		if cur.Len() > 0 {
			tokens = append(tokens, cur.String())
			cur.Reset()
		}
	}
	inParens := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case inParens:
			cur.WriteByte(c)
			inParens = c != ')'
		case c == ',':
			flush()
			return tokens, s[i+1:]
		case strings.IndexByte(htmlWhitespace, c) >= 0:
			flush()
		default:
			cur.WriteByte(c)
			inParens = c == '('
		}
	}
	flush()
	return tokens, ""
}

// srcsetCandidateFrom builds a candidate from its URL and descriptors. It
// reports false where the spec drops the candidate: a repeated or conflicting
// descriptor (x alongside w or h), a malformed or out-of-range number, or h
// without w. A valid h descriptor is otherwise unused.
func srcsetCandidateFrom(url string, descriptors []string) (srcsetCandidate, bool) {
	c := srcsetCandidate{URL: url}
	if url == "" {
		return c, false
	}
	hasHeight := false
	for _, d := range descriptors {
		value, unit := d[:len(d)-1], d[len(d)-1]
		switch {
		case unit == 'w' && c.Width == 0 && !c.HasDensity && srcsetIntegerRe.MatchString(value):
			n, err := strconv.Atoi(value)
			if err != nil || n <= 0 {
				return c, false
			}
			c.Width = float64(n)
		case unit == 'x' && c.Width == 0 && !c.HasDensity && !hasHeight && srcsetFloatRe.MatchString(value):
			f, err := strconv.ParseFloat(value, 64)
			if err != nil || f < 0 {
				return c, false
			}
			c.Density, c.HasDensity = f, true
		case unit == 'h' && !hasHeight && !c.HasDensity && srcsetIntegerRe.MatchString(value):
			if n, err := strconv.Atoi(value); err != nil || n <= 0 {
				return c, false
			}
			hasHeight = true
		default:
			return c, false
		}
	}
	return c, !hasHeight || c.Width > 0
}

// pickFromSrcset returns Chrome's choice among a srcset's candidates (plus src
// as 1x when none has a w descriptor), following Blink's HTMLSrcsetParser.
// A w descriptor is turned into a density by dividing it by the width sizes
// gives the image (sourceSizePx).
//
// Chrome takes the lowest density at least the device pixel ratio, but the
// one just below it when the ratio is under the geometric mean of the two
// (that exception never applies at a ratio of 1 or less). With nothing high
// enough it takes the highest. "" when there is no candidate.
func pickFromSrcset(srcset, sizes, src string) string {
	type candidate struct {
		url     string
		density float64
		isSrc   bool
	}
	var list []candidate
	ignoreSrc := false
	sourceSize := -1.0
	for _, c := range parseSrcset(srcset) {
		switch {
		case c.Width > 0:
			if sourceSize < 0 {
				sourceSize = sourceSizePx(sizes)
			}
			ignoreSrc = true
			list = append(list, candidate{url: c.URL, density: c.Width / sourceSize})
		case c.HasDensity:
			list = append(list, candidate{url: c.URL, density: c.Density})
		default:
			list = append(list, candidate{url: c.URL, density: 1})
		}
	}
	if src != "" {
		list = append(list, candidate{url: src, density: 1, isSrc: true})
	}
	sort.SliceStable(list, func(i, j int) bool { return list[i].density < list[j].density })

	var kept []candidate
	prev := -1.0
	for _, c := range list {
		if c.density != prev && !(ignoreSrc && c.isSrc) {
			kept = append(kept, c)
		}
		prev = c.density
	}
	if len(kept) == 0 {
		return ""
	}

	dpr := float64(jsengine.DevicePixelRatio)
	i := 0
	for ; i < len(kept)-1; i++ {
		next := kept[i+1].density
		if next < dpr {
			continue
		}
		cur := kept[i].density
		if (dpr <= 1 && dpr > cur) || dpr >= math.Sqrt(cur*next) {
			return kept[i+1].url
		}
		break
	}
	return kept[i].url
}

// sourceSizePx is the width in CSS px a sizes attribute gives an image on the
// crawl's screen: the length of the first entry whose condition matches. With
// no usable entry, or a leading "auto" (there is no layout), it is 100vw, as
// in Chrome for non-lazy images.
func sourceSizePx(sizes string) float64 {
	for i, entry := range splitTopLevel(sizes, ',') {
		cond, length := splitSizesEntry(strings.TrimSpace(entry))
		if i == 0 && cond == "" && strings.EqualFold(length, "auto") {
			break
		}
		if length == "" {
			continue
		}
		px, ok := cssLengthPx(length)
		if !ok || px < 0 {
			continue
		}
		if cond != "" {
			if matches, ok := evalMediaCondition(cond); !ok || !matches {
				continue
			}
		}
		return px
	}
	return float64(jsengine.ViewportWidth)
}

// splitSizesEntry splits one sizes entry into its media condition and its
// length, the entry's last component: a function like calc() or a single
// token. An entry ending in a parenthesized condition has no length.
func splitSizesEntry(entry string) (cond, length string) {
	if entry == "" {
		return "", ""
	}
	if strings.HasSuffix(entry, ")") {
		depth := 0
		for i := len(entry) - 1; i >= 0; i-- {
			switch entry[i] {
			case ')':
				depth++
			case '(':
				depth--
			}
			if depth == 0 {
				j := i
				for j > 0 && (isASCIILetter(entry[j-1]) || entry[j-1] == '-') {
					j--
				}
				if j == i {
					return entry, ""
				}
				return strings.TrimSpace(entry[:j]), entry[j:]
			}
		}
		return entry, ""
	}
	if i := strings.LastIndexAny(entry, htmlWhitespace); i >= 0 {
		return strings.TrimSpace(entry[:i]), entry[i+1:]
	}
	return "", entry
}

func isASCIILetter(c byte) bool { return c|0x20 >= 'a' && c|0x20 <= 'z' }

// splitTopLevel splits s on sep outside parentheses.
func splitTopLevel(s string, sep byte) []string {
	var parts []string
	depth, start := 0, 0
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '(':
			depth++
		case ')':
			depth--
		case sep:
			if depth == 0 {
				parts = append(parts, s[start:i])
				start = i + 1
			}
		}
	}
	return append(parts, s[start:])
}

// cssLengthPx evaluates a CSS length (a dimension, unitless 0, or calc(),
// min(), max() or clamp() of them) in px on the crawl's screen, assuming a
// 16px font. Percentages are rejected, as in sizes and media features.
func cssLengthPx(s string) (float64, bool) {
	p := cssExprParser{s: strings.ToLower(strings.TrimSpace(s))}
	v, ok := p.primary()
	p.skipSpace()
	if !ok || p.pos != len(p.s) {
		return 0, false
	}
	if v.dim == 0 && v.val == 0 {
		return 0, true
	}
	return v.val, v.dim == 1
}

// cssUnitPx is each CSS length unit in px on the crawl's screen, taking em and
// rem as 16px and ex and ch as half that.
var cssUnitPx = map[string]float64{
	"px": 1, "em": 16, "rem": 16, "ex": 8, "ch": 8,
	"in": 96, "cm": 96 / 2.54, "mm": 96 / 25.4, "q": 96 / 101.6, "pt": 96.0 / 72, "pc": 16,
	"vw": jsengine.ViewportWidth / 100.0, "svw": jsengine.ViewportWidth / 100.0,
	"lvw": jsengine.ViewportWidth / 100.0, "dvw": jsengine.ViewportWidth / 100.0,
	"vh": jsengine.ViewportHeight / 100.0, "svh": jsengine.ViewportHeight / 100.0,
	"lvh": jsengine.ViewportHeight / 100.0, "dvh": jsengine.ViewportHeight / 100.0,
	"vmin": math.Min(jsengine.ViewportWidth, jsengine.ViewportHeight) / 100,
	"vmax": math.Max(jsengine.ViewportWidth, jsengine.ViewportHeight) / 100,
}

// cssValue is a number (dim 0) or a length in px (dim 1); a product of
// lengths has a higher dim and is no length at all.
type cssValue struct {
	val float64
	dim int
}

type cssExprParser struct {
	s   string
	pos int
}

func (p *cssExprParser) skipSpace() {
	for p.pos < len(p.s) && strings.IndexByte(htmlWhitespace, p.s[p.pos]) >= 0 {
		p.pos++
	}
}

func (p *cssExprParser) eat(c byte) bool {
	p.skipSpace()
	if p.pos < len(p.s) && p.s[p.pos] == c {
		p.pos++
		return true
	}
	return false
}

var cssNumberRe = regexp.MustCompile(`^[+-]?(?:[0-9]+(?:\.[0-9]*)?|\.[0-9]+)(?:e[+-]?[0-9]+)?([a-z]*)`)

// primary is a number, a dimension, a parenthesized sum, or a math function.
func (p *cssExprParser) primary() (cssValue, bool) {
	p.skipSpace()
	rest := p.s[p.pos:]
	if m := cssNumberRe.FindStringSubmatch(rest); m != nil {
		unit := m[1]
		num, err := strconv.ParseFloat(m[0][:len(m[0])-len(unit)], 64)
		if err != nil {
			return cssValue{}, false
		}
		p.pos += len(m[0])
		if unit == "" {
			return cssValue{val: num}, true
		}
		scale, ok := cssUnitPx[unit]
		return cssValue{val: num * scale, dim: 1}, ok
	}
	if p.eat('(') {
		v, ok := p.sum()
		return v, ok && p.eat(')')
	}
	for _, fn := range []string{"calc", "min", "max", "clamp"} {
		if !strings.HasPrefix(rest, fn+"(") {
			continue
		}
		p.pos += len(fn) + 1
		var args []cssValue
		for {
			v, ok := p.sum()
			if !ok {
				return cssValue{}, false
			}
			args = append(args, v)
			if p.eat(')') {
				break
			}
			if !p.eat(',') {
				return cssValue{}, false
			}
		}
		return cssMathFunction(fn, args)
	}
	return cssValue{}, false
}

// cssMathFunction applies calc(), min(), max() or clamp(); all arguments must
// have the same dimension.
func cssMathFunction(fn string, args []cssValue) (cssValue, bool) {
	for _, a := range args[1:] {
		if a.dim != args[0].dim {
			return cssValue{}, false
		}
	}
	switch {
	case fn == "calc" && len(args) == 1:
		return args[0], true
	case fn == "min" || fn == "max":
		v := args[0]
		for _, a := range args[1:] {
			if (fn == "min") == (a.val < v.val) {
				v = a
			}
		}
		return v, true
	case fn == "clamp" && len(args) == 3:
		return cssValue{val: math.Max(args[0].val, math.Min(args[1].val, args[2].val)), dim: args[0].dim}, true
	}
	return cssValue{}, false
}

func (p *cssExprParser) sum() (cssValue, bool) {
	v, ok := p.product()
	for ok {
		var sign float64
		switch {
		case p.eat('+'):
			sign = 1
		case p.eat('-'):
			sign = -1
		default:
			return v, true
		}
		w, wok := p.product()
		if !wok || w.dim != v.dim {
			return cssValue{}, false
		}
		v.val += sign * w.val
	}
	return cssValue{}, false
}

func (p *cssExprParser) product() (cssValue, bool) {
	v, ok := p.primary()
	for ok {
		switch {
		case p.eat('*'):
			w, wok := p.primary()
			if !wok {
				return cssValue{}, false
			}
			v = cssValue{val: v.val * w.val, dim: v.dim + w.dim}
		case p.eat('/'):
			w, wok := p.primary()
			if !wok || w.val == 0 {
				return cssValue{}, false
			}
			v = cssValue{val: v.val / w.val, dim: v.dim - w.dim}
		default:
			return v, true
		}
	}
	return cssValue{}, false
}

// mediaQueryListMatches reports whether a media query list matches the
// crawl's screen (jsengine's viewport, fine hovering pointer, landscape, light
// scheme). An empty list matches; an unparseable query does not, as in Chrome.
func mediaQueryListMatches(list string) bool {
	if strings.TrimSpace(list) == "" {
		return true
	}
	for _, q := range splitTopLevel(list, ',') {
		if mediaQueryMatches(q) {
			return true
		}
	}
	return false
}

// mediaQueryMatches evaluates one query: either a bare condition, or an
// optional "not" or "only", a media type, and an optional "and" condition.
// Only "all" and "screen" describe the crawl's screen; other known types
// don't match, and an unknown type makes the query invalid (no match, even
// under "not").
func mediaQueryMatches(q string) bool {
	q = strings.ToLower(strings.TrimSpace(q))
	if rest, ok := cutWord(q, "not"); strings.HasPrefix(q, "(") || ok && strings.HasPrefix(rest, "(") {
		m, ok := evalMediaCondition(q)
		return ok && m
	}
	negate := false
	if rest, ok := cutWord(q, "not"); ok {
		negate, q = true, rest
	} else if rest, ok := cutWord(q, "only"); ok {
		q = rest
	}
	typ, rest, _ := strings.Cut(q, " ")
	var typeMatches bool
	switch typ {
	case "all", "screen":
		typeMatches = true
	case "print", "speech", "tty", "tv", "projection", "handheld", "braille", "embossed", "aural":
	default:
		return false
	}
	matches := typeMatches
	if rest = strings.TrimSpace(rest); rest != "" {
		cond, ok := cutWord(rest, "and")
		if !ok {
			return false
		}
		m, ok := evalMediaCondition(cond)
		if !ok {
			return false
		}
		matches = typeMatches && m
	}
	return matches != negate
}

// cutWord cuts a leading keyword followed by whitespace or "(".
func cutWord(s, word string) (string, bool) {
	if !strings.HasPrefix(s, word) || len(s) == len(word) {
		return s, false
	}
	if next := s[len(word)]; next != '(' && strings.IndexByte(htmlWhitespace, next) < 0 {
		return s, false
	}
	return strings.TrimSpace(s[len(word):]), true
}

// evalMediaCondition evaluates "not (x)", "(x) and (y) ...", or
// "(x) or (y) ...", where each group is a media feature or a nested
// condition. The second result is false when it doesn't parse.
func evalMediaCondition(s string) (bool, bool) {
	s = strings.ToLower(strings.TrimSpace(s))
	if rest, ok := cutWord(s, "not"); ok {
		groups, ops, ok := mediaConditionGroups(rest)
		if !ok || len(groups) != 1 || len(ops) != 0 {
			return false, false
		}
		m, ok := evalMediaInParens(groups[0])
		return !m, ok
	}
	groups, ops, ok := mediaConditionGroups(s)
	if !ok || len(groups) == 0 {
		return false, false
	}
	result, ok := evalMediaInParens(groups[0])
	if !ok {
		return false, false
	}
	for i, op := range ops {
		if op != ops[0] {
			return false, false
		}
		m, ok := evalMediaInParens(groups[i+1])
		if !ok {
			return false, false
		}
		if op == "and" {
			result = result && m
		} else {
			result = result || m
		}
	}
	return result, true
}

// mediaConditionGroups splits "(a) and (b) or ..." into the groups' contents
// and the keywords between them.
func mediaConditionGroups(s string) (groups, ops []string, ok bool) {
	i := 0
	for {
		for i < len(s) && strings.IndexByte(htmlWhitespace, s[i]) >= 0 {
			i++
		}
		if i >= len(s) || s[i] != '(' {
			return nil, nil, false
		}
		depth, j := 0, i
		for ; j < len(s); j++ {
			if s[j] == '(' {
				depth++
			} else if s[j] == ')' {
				if depth--; depth == 0 {
					break
				}
			}
		}
		if j == len(s) {
			return nil, nil, false
		}
		groups = append(groups, s[i+1:j])
		rest := strings.TrimSpace(s[j+1:])
		if rest == "" {
			return groups, ops, true
		}
		op, after, _ := strings.Cut(rest, " ")
		if op != "and" && op != "or" {
			if strings.HasPrefix(rest, "and(") || strings.HasPrefix(rest, "or(") {
				op, after = rest[:strings.IndexByte(rest, '(')], rest[strings.IndexByte(rest, '('):]
			} else {
				return nil, nil, false
			}
		}
		ops = append(ops, op)
		s, i = after, 0
	}
}

func evalMediaInParens(inner string) (bool, bool) {
	inner = strings.TrimSpace(inner)
	if strings.HasPrefix(inner, "(") || strings.HasPrefix(inner, "not ") || strings.HasPrefix(inner, "not(") {
		return evalMediaCondition(inner)
	}
	return evalMediaFeature(inner)
}

// mediaFeatureValues are the crawl's screen as media features: numbers, with
// lengths in px and resolutions in dppx. Features with keyword values are in
// mediaFeatureKeywords.
var mediaFeatureValues = map[string]float64{
	"width": jsengine.ViewportWidth, "height": jsengine.ViewportHeight,
	"device-width": jsengine.ViewportWidth, "device-height": jsengine.ViewportHeight,
	"aspect-ratio":        float64(jsengine.ViewportWidth) / jsengine.ViewportHeight,
	"device-aspect-ratio": float64(jsengine.ViewportWidth) / jsengine.ViewportHeight,
	"resolution":          jsengine.DevicePixelRatio, "-webkit-device-pixel-ratio": jsengine.DevicePixelRatio,
	"color": 8, "color-index": 0, "monochrome": 0, "grid": 0,
}

var mediaFeatureKeywords = map[string]string{
	"orientation": "landscape", "hover": "hover", "any-hover": "hover", "pointer": "fine",
	"any-pointer": "fine", "prefers-color-scheme": "light", "prefers-reduced-motion": "no-preference",
	"prefers-reduced-transparency": "no-preference", "prefers-contrast": "no-preference",
	"forced-colors": "none", "display-mode": "browser", "scripting": "enabled", "update": "fast",
	"color-gamut": "srgb", "dynamic-range": "standard", "video-dynamic-range": "standard",
	"overflow-block": "scroll", "overflow-inline": "scroll",
}

var mediaRangeOpRe = regexp.MustCompile(`<=|>=|<|>|=`)

// evalMediaFeature evaluates one feature: "name", "name: value",
// "min-name: value", or the range forms "name >= value" and
// "value < name <= value".
func evalMediaFeature(f string) (bool, bool) {
	if name, value, ok := strings.Cut(f, ":"); ok {
		name, value = strings.TrimSpace(name), strings.TrimSpace(value)
		if kw, ok := mediaFeatureKeywords[name]; ok {
			return value == kw, true
		}
		op := "="
		if base, ok := strings.CutPrefix(name, "min-"); ok {
			name, op = base, ">="
		} else if base, ok := strings.CutPrefix(name, "max-"); ok {
			name, op = base, "<="
		} else if base, ok := strings.CutPrefix(name, "-webkit-min-"); ok {
			name, op = "-webkit-"+base, ">="
		} else if base, ok := strings.CutPrefix(name, "-webkit-max-"); ok {
			name, op = "-webkit-"+base, "<="
		}
		have, ok := mediaFeatureValues[name]
		if !ok {
			return false, false
		}
		want, ok := mediaFeatureValue(name, value)
		if !ok {
			return false, false
		}
		return compareMedia(have, op, want), true
	}
	if !mediaRangeOpRe.MatchString(f) {
		name := strings.TrimSpace(f)
		if kw, ok := mediaFeatureKeywords[name]; ok {
			return kw != "none" && kw != "no-preference", true
		}
		have, ok := mediaFeatureValues[name]
		return have != 0, ok
	}
	ops := mediaRangeOpRe.FindAllString(f, -1)
	parts := mediaRangeOpRe.Split(f, -1)
	for i := range parts {
		parts[i] = strings.TrimSpace(parts[i])
	}
	switch len(parts) {
	case 2:
		if have, ok := mediaFeatureValues[parts[0]]; ok {
			want, ok := mediaFeatureValue(parts[0], parts[1])
			return ok && compareMedia(have, ops[0], want), ok
		}
		if have, ok := mediaFeatureValues[parts[1]]; ok {
			want, ok := mediaFeatureValue(parts[1], parts[0])
			return ok && compareMedia(want, ops[0], have), ok
		}
	case 3:
		have, ok := mediaFeatureValues[parts[1]]
		if !ok {
			return false, false
		}
		lo, ok1 := mediaFeatureValue(parts[1], parts[0])
		hi, ok2 := mediaFeatureValue(parts[1], parts[2])
		if !ok1 || !ok2 {
			return false, false
		}
		return compareMedia(lo, ops[0], have) && compareMedia(have, ops[1], hi), true
	}
	return false, false
}

// compareMedia compares with a small tolerance, so a computed value such as
// an aspect ratio still equals the same value written in the query.
func compareMedia(a float64, op string, b float64) bool {
	const eps = 1e-9
	switch op {
	case "<":
		return a < b-eps
	case "<=":
		return a <= b+eps
	case ">":
		return a > b+eps
	case ">=":
		return a >= b-eps
	}
	return math.Abs(a-b) <= eps
}

// mediaFeatureValue parses value in the units of the named feature: a length
// for sizes, a ratio for aspect ratios, a resolution, or a number.
func mediaFeatureValue(name, value string) (float64, bool) {
	value = strings.TrimSpace(value)
	switch {
	case strings.HasSuffix(name, "aspect-ratio"):
		num, den, isRatio := strings.Cut(value, "/")
		n, err1 := strconv.ParseFloat(strings.TrimSpace(num), 64)
		if !isRatio {
			return n, err1 == nil
		}
		d, err2 := strconv.ParseFloat(strings.TrimSpace(den), 64)
		return n / d, err1 == nil && err2 == nil && d != 0
	case name == "resolution":
		for unit, scale := range map[string]float64{"dppx": 1, "x": 1, "dpi": 1.0 / 96, "dpcm": 2.54 / 96} {
			if num, ok := strings.CutSuffix(value, unit); ok {
				n, err := strconv.ParseFloat(num, 64)
				if err == nil {
					return n * scale, true
				}
			}
		}
		return 0, false
	case name == "width" || name == "height" || name == "device-width" || name == "device-height":
		return cssLengthPx(value)
	}
	n, err := strconv.ParseFloat(value, 64)
	return n, err == nil
}
