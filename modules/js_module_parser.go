package modules

import (
	"regexp"
	"strings"
)

// jsFromImportRe matches static `import ... from "x"` and `export ... from
// "x"`. `\s*` admits minified output (`import{a}from"x"`), and `[^;()'"]*?`
// keeps a match within one statement.
var jsFromImportRe = regexp.MustCompile(`\b(?:import|export)\s*[^;()'"]*?\bfrom\s*["']([^"']+)["']`)

// jsBareImportRe matches side-effect imports: `import "x"` with no `from`.
var jsBareImportRe = regexp.MustCompile(`\bimport\s*["']([^"']+)["']`)

// jsDynamicImportRe matches `import("x")` with a string literal argument;
// template-literal or variable arguments cannot be resolved statically.
var jsDynamicImportRe = regexp.MustCompile(`\bimport\s*\(\s*["']([^"']+)["']`)

// ExtractJSModuleCandidates scans JavaScript for ES-module import specifiers.
// goja cannot execute module scripts, so this scan is how code-split module
// chunks are discovered. Like ExtractCSSCandidates it runs on every
// JavaScript response (and on inline module scripts); a script without
// imports yields nothing. baseURL resolves relative imports; pageURL becomes
// the candidates' InitiatorURL (see ExtractCSSCandidates for why they differ).
func ExtractJSModuleCandidates(baseURL string, pageURL string, jsText string) []FetchCandidate {
	var candidates []FetchCandidate
	seen := make(map[string]struct{})

	add := func(raw string) {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			return
		}

		resolved, ok := resolveHTMLURL(baseURL, raw)
		if !ok {
			return
		}

		if _, ok := seen[resolved]; ok {
			return
		}
		seen[resolved] = struct{}{}

		candidates = append(candidates, FetchCandidate{
			URL:          resolved,
			Kind:         CandidateScript,
			Source:       "js:import",
			InitiatorURL: pageURL,
		})
	}

	for _, match := range jsFromImportRe.FindAllStringSubmatch(jsText, -1) {
		add(match[1])
	}

	for _, match := range jsBareImportRe.FindAllStringSubmatch(jsText, -1) {
		add(match[1])
	}

	for _, match := range jsDynamicImportRe.FindAllStringSubmatch(jsText, -1) {
		add(match[1])
	}

	return candidates
}
