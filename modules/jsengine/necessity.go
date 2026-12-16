package jsengine

import (
	"sort"

	"github.com/dop251/goja"
)

// Signal is a necessity signal: one kind of behaviour the browser stubs saw a
// script perform, such as registering an event listener, changing the DOM or
// requesting a URL. Each is attributed to the script that caused it (see
// necessityRecorder). Mapping signals to archival goals, and so deciding
// whether a script is needed, happens outside this package.
type Signal string

const (
	SignalNone          Signal = ""
	SignalListener      Signal = "listener"
	SignalDocumentWrite Signal = "document-write"
	SignalMediaSrc      Signal = "media-src"
	SignalStylesheet    Signal = "stylesheet"
	SignalLinkHref      Signal = "link-href"
	SignalScriptInject  Signal = "script-inject"
	SignalNetwork       Signal = "network"
	SignalNavigation    Signal = "navigation"

	// DOM mutation signals, which leave no URL behind for the URL recorder.
	SignalDOMInsert Signal = "dom-insert"
	SignalDOMRemove Signal = "dom-remove"
	SignalDOMText   Signal = "dom-text"
	SignalDOMStyle  Signal = "dom-style"
	SignalDOMAttr   Signal = "dom-attr"

	// Signals that a script left work behind for later (e.g. a module loader
	// registering into a global it installed). What that work will do is not
	// observable, so these name no goal; they keep "no signal" from meaning
	// "did nothing" for such scripts.
	SignalGlobalDefine    Signal = "global-define"
	SignalDeferredWork    Signal = "deferred-work"
	SignalComponentDefine Signal = "component-define"
)

// AllSignals lists every signal the stubs can emit (excluding SignalNone), so
// consumers can check their per-signal tables for completeness.
// TestAllSignalsIsComplete keeps it in step with the const block.
var AllSignals = []Signal{
	SignalListener,
	SignalDocumentWrite,
	SignalMediaSrc,
	SignalStylesheet,
	SignalLinkHref,
	SignalScriptInject,
	SignalNetwork,
	SignalNavigation,
	SignalDOMInsert,
	SignalDOMRemove,
	SignalDOMText,
	SignalDOMStyle,
	SignalDOMAttr,
	SignalGlobalDefine,
	SignalDeferredWork,
	SignalComponentDefine,
}

// globalSnapshot records the global object's properties and their values, so
// what a script installs can be told apart from what was already there.
// Values matter because the engine pre-defines shims such as "$" and
// "jQuery", which a real library replaces rather than adds.
func globalSnapshot(runtime *goja.Runtime) map[string]goja.Value {
	keys := runtime.GlobalObject().Keys()

	out := make(map[string]goja.Value, len(keys))
	for _, key := range keys {
		out[key] = runtime.GlobalObject().Get(key)
	}

	return out
}

// noteInstalledGlobals records SignalGlobalDefine if the script added or
// replaced a global that carries properties of its own (e.g. jQuery's "$" or
// a bundler's chunk registry). Requiring properties keeps plain top-level
// vars and functions from triggering it.
func noteInstalledGlobals(
	runtime *goja.Runtime,
	signals *necessityRecorder,
	before map[string]goja.Value,
) {
	if signals == nil {
		return
	}

	global := runtime.GlobalObject()

	for _, key := range global.Keys() {
		value := global.Get(key)
		if value == nil || goja.IsUndefined(value) || goja.IsNull(value) {
			continue
		}

		// Unchanged since before the script ran.
		if previous, existed := before[key]; existed && previous != nil && previous.SameAs(value) {
			continue
		}

		// Functions are objects too, so this also covers callables like jQuery.
		if object, isObject := value.(*goja.Object); isObject && len(object.Keys()) > 0 {
			signals.note(SignalGlobalDefine)
			return
		}
	}
}

// signalForAPI maps a urlRecorder API label to the signal it evidences.
// Unlisted labels carry no signal; notably "static-scan" and "webpack-chunk",
// which come from reading a script's text rather than from its behaviour.
var signalForAPI = map[string]Signal{
	"document.write":   SignalDocumentWrite,
	"fetch":            SignalNetwork,
	"xhr":              SignalNetwork,
	"dynamic-import":   SignalNetwork,
	"location.href":    SignalNavigation,
	"location.assign":  SignalNavigation,
	"location.replace": SignalNavigation,
	// Setting a script's src, or appending a script node that has one.
	"element.script.src":         SignalScriptInject,
	"element.script.appendChild": SignalScriptInject,
	"element.a.href":             SignalLinkHref,
	"element.link.href":          SignalStylesheet,
	"element.img.src":            SignalMediaSrc,
	"element.image.src":          SignalMediaSrc,
	"element.video.src":          SignalMediaSrc,
	"element.audio.src":          SignalMediaSrc,
	"element.source.src":         SignalMediaSrc,
}

// scriptSignals is one script's accumulated evidence.
type scriptSignals struct {
	counts   map[Signal]int
	executed bool
	failed   bool
	timedOut bool
}

// necessityRecorder accumulates, per script URL, the signals that fired while
// that script, or a callback it registered, was running. The empty key
// collects all inline scripts. Not locked: only the session's owner goroutine
// executes JS.
type necessityRecorder struct {
	current string
	scripts map[string]*scriptSignals
}

func newNecessityRecorder() *necessityRecorder {
	return &necessityRecorder{scripts: make(map[string]*scriptSignals)}
}

// entry returns scriptURL's evidence, creating it on first use.
func (n *necessityRecorder) entry(scriptURL string) *scriptSignals {
	if existing := n.scripts[scriptURL]; existing != nil {
		return existing
	}
	entry := &scriptSignals{counts: make(map[Signal]int)}
	n.scripts[scriptURL] = entry
	return entry
}

// enter attributes signals to scriptURL until the returned func runs, which
// restores the previous attribution (spans nest, e.g. a task drained inside
// another script).
func (n *necessityRecorder) enter(scriptURL string) func() {
	previous := n.current
	n.current = scriptURL
	return func() { n.current = previous }
}

// note records one signal against the script currently executing.
func (n *necessityRecorder) note(signal Signal) {
	if signal == SignalNone {
		return
	}
	n.entry(n.current).counts[signal]++
}

// noteAPI records whatever signal a urlRecorder API label evidences.
func (n *necessityRecorder) noteAPI(api string) {
	n.note(signalForAPI[api])
}

// markResult records that scriptURL ran, whether it failed (parse error,
// timeout, panic or interrupt) and whether it timed out. An empty signal set
// from a failed script means "could not tell", not "does nothing".
func (n *necessityRecorder) markResult(scriptURL string, failed bool, timedOut bool) {
	entry := n.entry(scriptURL)
	entry.executed = true
	if failed {
		entry.failed = true
	}
	if timedOut {
		entry.timedOut = true
	}
}

// snapshot copies the accumulated evidence out for Result, sorted by script
// URL.
func (n *necessityRecorder) snapshot() []ScriptNecessity {
	if len(n.scripts) == 0 {
		return nil
	}

	urls := make([]string, 0, len(n.scripts))
	for url := range n.scripts {
		urls = append(urls, url)
	}
	sort.Strings(urls)

	out := make([]ScriptNecessity, 0, len(urls))
	for _, url := range urls {
		entry := n.scripts[url]
		counts := make(map[Signal]int, len(entry.counts))
		for signal, count := range entry.counts {
			counts[signal] = count
		}
		out = append(out, ScriptNecessity{
			ScriptURL: url,
			Signals:   counts,
			Executed:  entry.executed,
			Failed:    entry.failed,
			TimedOut:  entry.timedOut,
		})
	}
	return out
}
