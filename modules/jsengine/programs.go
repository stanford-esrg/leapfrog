package jsengine

import (
	"container/list"
	"errors"
	"strings"
	"sync"

	"github.com/dop251/goja"
	"github.com/dop251/goja/parser"
)

// ProgramCache shares compiled external scripts between page sessions. A
// goja.Program is not tied to a runtime, so each source is compiled once;
// compile failures are cached too.
//
// Entries are keyed by script URL; a lookup with different source recompiles
// and replaces the entry. Concurrent first lookups share one compile. Bounded
// by total source bytes with LRU eviction. A nil cache compiles every time.
type ProgramCache struct {
	mu        sync.Mutex
	maxBytes  int
	bytes     int
	lru       *list.List               // front = most recently used
	entries   map[string]*list.Element // script URL -> element holding *compiledScript
	compiling map[string]*compileCall
	compiles  int
}

type compiledScript struct {
	url     string
	source  string
	program *goja.Program
	// compileErr is the error RunScript reported, kept as text so every page
	// logs the same message.
	compileErr string
}

// compileCall is a compile in progress, which lookups of the same URL and
// source wait on instead of compiling again.
type compileCall struct {
	source string
	done   chan struct{}
	result *compiledScript
}

// NewProgramCache returns a cache holding programs for at most maxBytes of
// source, or nil (no sharing) when maxBytes is not positive.
func NewProgramCache(maxBytes int) *ProgramCache {
	if maxBytes <= 0 {
		return nil
	}
	return &ProgramCache{
		maxBytes:  maxBytes,
		lru:       list.New(),
		entries:   make(map[string]*list.Element),
		compiling: make(map[string]*compileCall),
	}
}

// Compiles reports how many sources have been compiled, for tests and the
// run summary.
func (c *ProgramCache) Compiles() int {
	if c == nil {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.compiles
}

// lookup returns the compiled form of source, compiling it at most once per
// (url, source) while cached. runtime is used only to format compile errors
// as RunScript would.
func (c *ProgramCache) lookup(runtime *goja.Runtime, url, source string) *compiledScript {
	c.mu.Lock()
	if element, ok := c.entries[url]; ok {
		entry := element.Value.(*compiledScript)
		if entry.source == source {
			c.lru.MoveToFront(element)
			c.mu.Unlock()
			return entry
		}
	}
	if call, ok := c.compiling[url]; ok && call.source == source {
		c.mu.Unlock()
		<-call.done
		return call.result
	}
	call := &compileCall{source: source, done: make(chan struct{})}
	c.compiling[url] = call
	c.compiles++
	c.mu.Unlock()

	// Deferred so a panicking compile still releases waiters; the panic
	// propagates to this page's executeScript recover.
	var entry *compiledScript
	defer func() {
		c.mu.Lock()
		if c.compiling[url] == call {
			delete(c.compiling, url)
		}
		if entry != nil {
			c.store(entry)
		}
		c.mu.Unlock()

		call.result = entry
		if call.result == nil {
			call.result = &compiledScript{url: url, source: source, compileErr: "compiling " + url + " panicked on another page"}
		}
		close(call.done)
	}()

	entry = compileScript(runtime, url, source)
	return entry
}

// store adds or replaces entry and evicts least recently used entries until
// the cache fits maxBytes. A source larger than the whole cache is not kept.
// The caller holds c.mu.
func (c *ProgramCache) store(entry *compiledScript) {
	if len(entry.source) > c.maxBytes {
		return
	}
	if element, ok := c.entries[entry.url]; ok {
		c.bytes -= len(element.Value.(*compiledScript).source)
		element.Value = entry
		c.lru.MoveToFront(element)
	} else {
		c.entries[entry.url] = c.lru.PushFront(entry)
	}
	c.bytes += len(entry.source)
	for c.bytes > c.maxBytes {
		oldest := c.lru.Back()
		evicted := oldest.Value.(*compiledScript)
		c.lru.Remove(oldest)
		delete(c.entries, evicted.url)
		c.bytes -= len(evicted.source)
	}
}

// compileScript applies prepareSource's syntax rewrites, then compiles the
// result the way RunScript would: source maps disabled (as in the session's
// parser options), sloppy mode, global code.
func compileScript(runtime *goja.Runtime, url, source string) *compiledScript {
	entry := &compiledScript{url: url, source: source}
	rewritten := prepareSource(url, source)

	ast, err := goja.Parse(url, rewritten, parser.WithDisableSourceMaps)
	if err == nil {
		entry.program, err = goja.CompileAST(ast, false)
	}
	if err != nil {
		entry.program = nil
		// Let RunScript build the error so it matches its formatting; it fails
		// at compile time, before running anything.
		if _, runErr := runtime.RunScript(url, rewritten); runErr != nil {
			entry.compileErr = runErr.Error()
		} else {
			entry.compileErr = err.Error()
		}
	}
	return entry
}

// prepareSource applies neutralizeUnsupportedSyntax and, only if the result
// does not parse, neutralizeHTMLComments: a "<!--" line inside a template
// literal is string content and must not be rewritten.
func prepareSource(name, source string) string {
	rewritten := neutralizeUnsupportedSyntax(source)
	if (!strings.Contains(rewritten, "<!--") && !strings.Contains(rewritten, "-->")) ||
		!htmlCommentLine.MatchString(rewritten) {
		return rewritten
	}
	if _, err := goja.Parse(name, rewritten, parser.WithDisableSourceMaps); err == nil {
		return rewritten
	}
	return neutralizeHTMLComments(rewritten)
}

// compileFor compiles a script for executeScript, using the cache for
// external scripts. Compiling separately keeps compile time out of the
// script's execution budget.
func (s *PageJSSession) compileFor(label string, script Script) (*goja.Program, error) {
	var compiled *compiledScript
	if s.opts.Programs == nil || script.ScriptURL == "" {
		compiled = compileScript(s.runtime, label, script.Source)
	} else {
		compiled = s.opts.Programs.lookup(s.runtime, script.ScriptURL, script.Source)
	}
	if compiled.program == nil {
		return nil, errors.New(compiled.compileErr)
	}
	return compiled.program, nil
}
