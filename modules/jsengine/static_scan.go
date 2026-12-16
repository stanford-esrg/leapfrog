package jsengine

import (
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/dop251/goja"
)

// maxScannedURLs bounds the URLs a session records from scanning script text
// ("static-scan" and "webpack-chunk"), separately from the cap on URLs from
// running scripts (urlRecorder.max). It also bounds the chunk names kept from
// one script.
const maxScannedURLs = 5000

// isScannedAPI reports whether a recorder label marks a URL found in a
// script's text rather than produced by running it.
func isScannedAPI(api string) bool {
	return api == "static-scan" || api == "webpack-chunk"
}

// scriptScan is what a script's text names, found without running it.
type scriptScan struct {
	// literals are absolute URLs and root-relative asset paths, as written.
	literals []string
	chunks   webpackChunks
}

// scriptScans caches scans of external scripts by URL and length, across
// sessions: pages of a site share bundles, and a bundle can be several MB of
// text.
var scriptScans = struct {
	sync.Mutex
	entries map[string]scriptScan
}{entries: map[string]scriptScan{}}

// scriptScanCacheEntries bounds scriptScans; when full it starts over.
const scriptScanCacheEntries = 4096

// scanScriptText scans script's source for the URLs it names.
func scanScriptText(script Script) scriptScan {
	if script.ScriptURL == "" {
		return scanSource(script.Source)
	}
	key := script.ScriptURL + "\x00" + strconv.Itoa(len(script.Source))
	scriptScans.Lock()
	scan, ok := scriptScans.entries[key]
	scriptScans.Unlock()
	if ok {
		return scan
	}
	scan = scanSource(script.Source)
	scriptScans.Lock()
	if len(scriptScans.entries) >= scriptScanCacheEntries {
		scriptScans.entries = map[string]scriptScan{}
	}
	scriptScans.entries[key] = scan
	scriptScans.Unlock()
	return scan
}

func scanSource(source string) scriptScan {
	return scriptScan{
		literals: extractStaticURLFallback(source),
		chunks:   findWebpackChunks(source),
	}
}

// onScriptHost resolves a root-relative path found in a cross-origin script
// against the script's own host, when the path starts with the same directory
// as the script's. A loader that names its sibling files that way builds their
// URLs from its own location: Transcend's consent manager, served from
// transcend-cdn.com/cm/<id>/airgap.js, names "/cm/<id>/ui.js", which the
// recorder would resolve against the page. It returns "" otherwise.
func onScriptHost(scriptURL, pageURL, raw string) string {
	if scriptURL == "" || !strings.HasPrefix(raw, "/") || strings.HasPrefix(raw, "//") {
		return ""
	}
	script, err := url.Parse(scriptURL)
	if err != nil || script.Host == "" {
		return ""
	}
	if page, err := url.Parse(pageURL); err == nil && strings.EqualFold(page.Host, script.Host) {
		return ""
	}
	dir := firstDirectory(script.Path)
	if dir == "" || firstDirectory(raw) != dir {
		return ""
	}
	return script.Scheme + "://" + script.Host + raw
}

// firstDirectory is a path's first segment when a further segment follows it
// ("cm" for "/cm/x/ui.js"), else "".
func firstDirectory(path string) string {
	rest := strings.TrimPrefix(path, "/")
	if i := strings.IndexByte(rest, '/'); i > 0 {
		return rest[:i]
	}
	return ""
}

// webpackChunks are the chunk files a webpack runtime can load on demand.
// Scripts name these only by id; the runtime turns an id into a file name
// (__webpack_require__.u for script chunks, .miniCssF for CSS) and prefixes
// the public path, so neither a stub nor a URL scan sees them unless the app
// runs far enough to ask for the chunk.
type webpackChunks struct {
	// publicPath is __webpack_require__.p as written. auto means there is no
	// usable literal, so webpack's "auto" applies: the script's directory.
	// names are the chunk file names, to be appended to either.
	publicPath string
	auto       bool
	names      []string
}

// urls returns the chunk URLs, before resolution against the page (as for
// a browser, a relative public path is relative to the document).
func (c webpackChunks) urls(scriptURL string) []string {
	if len(c.names) == 0 {
		return nil
	}
	prefix := c.publicPath
	if c.auto {
		// As webpack's "auto": the script's URL without query, fragment or
		// file name.
		if scriptURL == "" {
			return nil
		}
		dir := scriptURL
		if i := strings.IndexAny(dir, "?#"); i >= 0 {
			dir = dir[:i]
		}
		i := strings.LastIndex(dir, "/")
		if i < 0 {
			return nil
		}
		prefix = dir[:i+1]
	}
	out := make([]string, 0, len(c.names))
	for _, name := range c.names {
		// webpack concatenates; it does not resolve.
		out = append(out, prefix+name)
	}
	return out
}

// webpackRuntimeMarkers are strings every webpack 5 chunk-loading runtime
// carries, checked before any parsing.
var webpackRuntimeMarkers = []string{"ChunkLoadError", "Loading chunk "}

// webpackFilenameFn matches the assignment of a runtime's chunk-filename
// function; group 1 is the require function's name, group 3 starts the
// function itself.
var webpackFilenameFn = regexp.MustCompile(`([A-Za-z_$][\w$]*)\.(u|miniCssF)\s*=\s*(function\b|\(?\s*[A-Za-z_$][\w$]*\s*\)?\s*=>)`)

// chunkIDLiteral is a chunk id as minified code writes it: a number or a
// quoted name.
const chunkIDLiteral = `(\d+|"[^"\\\n]{1,200}"|'[^'\\\n]{1,200}')`

var (
	// Inside a filename function: {12:"vendors",...}[e] lookups and, in a
	// runtime that inlines them, if(12===e)return"..." chains.
	chunkIDKey     = regexp.MustCompile(`[{,]\s*` + chunkIDLiteral + `\s*:`)
	chunkIDCompare = regexp.MustCompile(chunkIDLiteral + `\s*===?\s*[A-Za-z_$]|[A-Za-z_$][\w$]*\s*===?\s*` + chunkIDLiteral)
	// Elsewhere in the bundle: require.e(id) calls, and the lazy context maps
	// import(`./${lang}/...`) compiles to, "./fr/web/":[moduleId,"chunk",...].
	chunkLoadCall = regexp.MustCompile(`\.e\(\s*` + chunkIDLiteral + `\s*\)`)
	chunkContext  = regexp.MustCompile(`["']\./[^"'\n]{0,200}["']\s*:\s*\[\s*\d+((?:\s*,\s*` + chunkIDLiteral + `)+)\s*\]`)
	chunkIDItem   = regexp.MustCompile(chunkIDLiteral)

	// chunkFileName is what a filename function must return to be fetched;
	// "undefined" in a name means the id was not one of its chunks.
	chunkFileName = regexp.MustCompile(`^[\w~@+-][\w./~@%+-]*\.(?:m?js|cjs|css)(?:\?[\w.=&%-]*)?$`)
)

const (
	// maxFilenameFnBytes bounds a filename function's text; an inlined
	// if-chain for 800 chunks is about 50 KB.
	maxFilenameFnBytes = 512 << 10
	// maxChunkIDs bounds the ids tried per function.
	maxChunkIDs = 5000
	// filenameFnBudget bounds evaluating one function for all its ids, since
	// a function may rebuild its id maps on every call. Scans are cached per
	// script URL.
	filenameFnBudget = 3 * time.Second
)

// findWebpackChunks finds a webpack runtime's chunk-filename functions in
// source and evaluates each, on its own, for every chunk id the source
// names. A function that needs the runtime's other state fails to evaluate
// and is skipped.
func findWebpackChunks(source string) webpackChunks {
	marked := false
	for _, marker := range webpackRuntimeMarkers {
		if strings.Contains(source, marker) {
			marked = true
			break
		}
	}
	if !marked {
		return webpackChunks{}
	}

	var chunks webpackChunks
	var bundleIDs []string // computed on first need
	seen := map[string]bool{}
	for _, m := range webpackFilenameFn.FindAllStringSubmatchIndex(source, -1) {
		owner := source[m[2]:m[3]]
		fnStart := m[6]
		fnEnd := scanExpressionEnd(source, fnStart, maxFilenameFnBytes)
		if fnEnd < 0 {
			continue
		}
		fn := source[fnStart:fnEnd]

		// A function that builds every name from the id (e+".js") lists no
		// ids itself; try the ids the rest of the bundle loads instead.
		ids := chunkIDsIn(fn)
		if len(ids) == 0 {
			if bundleIDs == nil {
				bundleIDs = bundleChunkIDs(source)
			}
			ids = bundleIDs
		}
		names := evalChunkNames(fn, ids)
		if len(names) == 0 {
			continue
		}
		if chunks.names == nil {
			chunks.publicPath, chunks.auto = webpackPublicPath(source, owner)
		}
		for _, name := range names {
			if !seen[name] && len(chunks.names) < maxScannedURLs {
				seen[name] = true
				chunks.names = append(chunks.names, name)
			}
		}
	}
	return chunks
}

// webpackPublicPath returns the literal the runtime assigns to owner.p, or
// auto when it computes one instead. A literal that is neither empty nor ends
// in "/" cannot be the path chunks load from, as webpack concatenates (it
// would give https://static.example.netchunks/...); the runtime replaces it
// before loading any, so it counts as auto too.
func webpackPublicPath(source, owner string) (string, bool) {
	re := regexp.MustCompile(regexp.QuoteMeta(owner) + `\.p\s*=\s*(?:"([^"\\\n]*)"|'([^'\\\n]*)')`)
	if m := re.FindStringSubmatch(source); m != nil {
		if p := m[1] + m[2]; p == "" || strings.HasSuffix(p, "/") {
			return p, false
		}
	}
	return "", true
}

// chunkIDsIn returns the chunk ids a filename function names itself, as
// object keys or in comparisons.
func chunkIDsIn(fn string) []string {
	var ids []string
	for _, m := range chunkIDKey.FindAllStringSubmatch(fn, -1) {
		ids = append(ids, m[1])
	}
	for _, m := range chunkIDCompare.FindAllStringSubmatch(fn, -1) {
		ids = append(ids, m[1]+m[2])
	}
	return uniqueChunkIDs(ids)
}

// bundleChunkIDs returns the chunk ids named elsewhere in the bundle: in
// require.e calls and lazy context maps.
func bundleChunkIDs(source string) []string {
	ids := []string{}
	for _, m := range chunkLoadCall.FindAllStringSubmatch(source, -1) {
		ids = append(ids, m[1])
	}
	for _, m := range chunkContext.FindAllStringSubmatch(source, -1) {
		for _, item := range chunkIDItem.FindAllString(m[1], -1) {
			ids = append(ids, item)
		}
	}
	return uniqueChunkIDs(ids)
}

// uniqueChunkIDs unquotes ids, drops repeats and caps the count.
func uniqueChunkIDs(raw []string) []string {
	seen := map[string]bool{}
	var ids []string
	for _, id := range raw {
		if len(id) >= 2 && (id[0] == '"' || id[0] == '\'') {
			id = id[1 : len(id)-1]
		}
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		ids = append(ids, id)
		if len(ids) == maxChunkIDs {
			break
		}
	}
	return ids
}

// evalChunkNames calls the filename function fn for each id in a fresh
// runtime and keeps the results that look like chunk file names. Numeric ids
// are passed as numbers, as the runtime passes them. It stops at the first
// call that throws or runs out of filenameFnBudget.
func evalChunkNames(fn string, ids []string) []string {
	if len(ids) == 0 {
		return nil
	}
	rt := goja.New()
	timer := time.AfterFunc(filenameFnBudget, func() { rt.Interrupt("chunk filename budget") })
	defer timer.Stop()

	value, err := rt.RunString("(" + fn + ")")
	if err != nil {
		return nil
	}
	call, ok := goja.AssertFunction(value)
	if !ok {
		return nil
	}
	var names []string
	for _, id := range ids {
		arg := rt.ToValue(id)
		if n, err := strconv.ParseInt(id, 10, 64); err == nil {
			arg = rt.ToValue(n)
		}
		result, err := call(goja.Undefined(), arg)
		if err != nil {
			// The function reads state outside itself, or ran out of time.
			break
		}
		name, ok := result.Export().(string)
		if !ok || strings.Contains(name, "undefined") || strings.Contains(name, "..") ||
			!chunkFileName.MatchString(name) {
			continue
		}
		names = append(names, name)
	}
	return names
}

// scanExpressionEnd returns the index just past the JavaScript expression
// starting at start: the first ',' or ';' outside brackets, strings and
// comments, or a closing bracket that ends an enclosing one, or len(src) if
// src ends first with every bracket closed. It returns -1 if the expression
// runs past limit bytes, or src ends inside a bracket or a block comment.
func scanExpressionEnd(src string, start, limit int) int {
	depth := 0
	for i := start; i < len(src); i++ {
		if i-start > limit {
			return -1
		}
		switch c := src[i]; c {
		case '"', '\'', '`':
			i = skipQuoted(src, i)
		case '/':
			if i+1 < len(src) && src[i+1] == '/' {
				for i < len(src) && src[i] != '\n' {
					i++
				}
			} else if i+1 < len(src) && src[i+1] == '*' {
				end := strings.Index(src[i+2:], "*/")
				if end < 0 {
					return -1
				}
				i += end + 3
			}
		case '(', '[', '{':
			depth++
		case ')', ']', '}':
			if depth == 0 {
				return i
			}
			depth--
		case ',', ';':
			if depth == 0 {
				return i
			}
		}
	}
	if depth == 0 {
		return len(src)
	}
	return -1
}

// skipQuoted returns the index of the quote closing the string that opens
// at src[i], or len(src) if the string is unterminated.
func skipQuoted(src string, i int) int {
	quote := src[i]
	for i++; i < len(src); i++ {
		switch src[i] {
		case '\\':
			i++
		case quote:
			return i
		}
	}
	return len(src)
}

// esModuleSyntax matches a top-level import or export statement (not a
// dynamic import(), which classic scripts may use), or import.meta anywhere.
var esModuleSyntax = regexp.MustCompile(`(?:^|[;}\n])\s*(?:export\s*(?:\{|\*|default\b|(?:const|let|var|function|class|async)\b)|import\s*(?:\{|\*\s*as\b|["'][^"'\n]+["']|[A-Za-z_$][\w$]*\s*(?:,|from\b)))|\bimport\.meta\b`)

// looksLikeESModule reports whether source, which failed to compile as a
// classic script, is an ES module.
func looksLikeESModule(source string) bool {
	return esModuleSyntax.MatchString(source)
}
