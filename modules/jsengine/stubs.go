package jsengine

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"hash/maphash"
	"math/rand"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/dop251/goja"
)

// NavigatorUserAgent is navigator.userAgent. modules.SetUserAgent replaces
// this default with the crawl's user agent at startup.
var NavigatorUserAgent = "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/126.0.0.0 Safari/537.36"

// NavigatorLanguages is navigator.languages (the first entry is
// navigator.language), matching the crawl's Accept-Language; see
// modules.SetAcceptLanguage. Set once at startup.
var NavigatorLanguages = []string{"en-US", "en"}

// The viewport the stubs report (innerWidth/innerHeight, screen,
// devicePixelRatio), also used to pick responsive images.
const (
	ViewportWidth    = 1366
	ViewportHeight   = 768
	DevicePixelRatio = 1
)

// dynamicImportPattern matches a dynamic import() call expression.
var dynamicImportPattern = regexp.MustCompile(`\bimport(\s*)\(`)

// neutralizeDynamicImports rewrites import(...) calls into calls to the
// __leapfrogDynamicImport stub so goja can parse the rest of the script.
func neutralizeDynamicImports(source string) string {
	return dynamicImportPattern.ReplaceAllString(source, "__leapfrogDynamicImport$1(")
}

// asyncGeneratorPattern and forAwaitPattern match async-iteration syntax
// (`async function*`, `for await (...)`) that goja's parser lacks.
var (
	asyncGeneratorPattern = regexp.MustCompile(`\basync(\s+)(function\s*\*)`)
	forAwaitPattern       = regexp.MustCompile(`\bfor(\s+)await(\s*\()`)
)

// neutralizeAsyncIteration turns async generators into plain generators and
// for-await loops into for-of loops. The result is not equivalent, but the
// rest of the script can then parse and run.
func neutralizeAsyncIteration(source string) string {
	source = asyncGeneratorPattern.ReplaceAllString(source, "$2")
	source = forAwaitPattern.ReplaceAllString(source, "for $2")
	return source
}

// neutralizeUnsupportedSyntax runs every known pre-parse rewrite for syntax
// goja's parser rejects outright.
func neutralizeUnsupportedSyntax(source string) string {
	source = neutralizeDynamicImports(source)
	source = neutralizeAsyncIteration(source)
	return source
}

// htmlCommentLine matches a line that opens with "<!--" or "-->" after any
// indentation.
var htmlCommentLine = regexp.MustCompile(`(?m)^([ \t]*)(<!--|-->)`)

// neutralizeHTMLComments turns the HTML-like comments allowed in classic
// scripts (ECMAScript Annex B), which goja rejects, into line comments.
func neutralizeHTMLComments(source string) string {
	return htmlCommentLine.ReplaceAllString(source, "$1//")
}

// urlRecorder collects what a page's scripts reveal: the URLs they request
// or reference, their necessity signals (see Signal: per-script evidence of
// what each script did, such as injecting a script or restyling an element),
// and the HTML and CSS they write.
type urlRecorder struct {
	pageURL string
	// max bounds the URLs found by running scripts (ranCount). URLs found by
	// reading script text (see isScannedAPI) count in scannedCount against
	// their own bound, maxScannedURLs, so a bundler runtime that lists
	// hundreds of chunk files cannot crowd out what scripts actually did.
	max          int
	ranCount     int
	scannedCount int
	urls         []DiscoveredURL
	// signals receives the per-script necessity evidence; every stub that
	// discovers a URL goes through record().
	signals *necessityRecorder
	// scriptSrcSeen holds script srcs already recorded by a .src/setAttribute
	// write, so attaching the node does not count the injection twice.
	scriptSrcSeen map[string]bool

	// markup is the HTML and CSS scripts wrote (see recordMarkup), up to
	// markupMax bytes; markupSeen drops repeats of text already kept.
	markup        []ScriptMarkup
	markupMax     int
	markupBytes   int
	markupDropped int
	markupSeed    maphash.Seed
	markupSeen    map[markupKey]struct{}
}

// markupKey identifies a kept text by its kind and a hash of its content.
type markupKey struct {
	kind MarkupKind
	sum  uint64
}

func newURLRecorder(pageURL string, max int) *urlRecorder {
	return &urlRecorder{
		pageURL:       pageURL,
		max:           max,
		signals:       newNecessityRecorder(),
		scriptSrcSeen: map[string]bool{},
	}
}

// keepMarkup has recordMarkup keep up to maxBytes of what the page's scripts
// write as HTML or CSS. Until it is called nothing is kept.
func (r *urlRecorder) keepMarkup(maxBytes int) {
	r.markupMax = maxBytes
	r.markupSeed = maphash.MakeSeed()
	r.markupSeen = make(map[markupKey]struct{})
}

// recordMarkup keeps text a script wrote as HTML or CSS, for the crawler to
// extract URLs from (see ScriptMarkup). Text that cannot reference anything
// is not kept: HTML with no tag, CSS with no url() or @import.
func (r *urlRecorder) recordMarkup(kind MarkupKind, api, text string) {
	if r.markupMax <= 0 || text == "" {
		return
	}
	switch kind {
	case MarkupHTML:
		if !strings.Contains(text, "<") {
			return
		}
	case MarkupCSS:
		if !strings.Contains(text, "url(") && !strings.Contains(text, "URL(") &&
			!strings.Contains(text, "@import") {
			return
		}
	}

	key := markupKey{kind: kind, sum: maphash.String(r.markupSeed, text)}
	if _, kept := r.markupSeen[key]; kept {
		return
	}
	if r.markupBytes+len(text) > r.markupMax {
		r.markupDropped++
		return
	}
	r.markupSeen[key] = struct{}{}
	r.markupBytes += len(text)
	r.markup = append(r.markup, ScriptMarkup{Kind: kind, API: api, Text: text})
}

// recordStyle is recordMarkup for a value a script assigned to a style
// property. Only a string value can carry a url().
func (r *urlRecorder) recordStyle(api string, value goja.Value) {
	if value == nil {
		return
	}
	if text, ok := value.Export().(string); ok {
		r.recordMarkup(MarkupCSS, api, text)
	}
}

// record adds raw, resolved against the page URL, as a URL found through
// api: a label naming the stub that saw it, such as "fetch" or
// "element.script.src". It notes the signal the label stands for (see
// signalForAPI) even when it then drops the URL for being over its bound,
// unresolvable or not http(s).
func (r *urlRecorder) record(raw, api string) {
	if raw == "" {
		return
	}

	// `s.src = url; parent.appendChild(s)` fires both script-injection labels
	// for one act, so only the first notes a signal. The URL is still recorded
	// under each label, since registerDynamicScripts reads the attach label.
	noteSignal := true
	switch api {
	case "element.script.src":
		r.scriptSrcSeen[raw] = true
	case "element.script.appendChild":
		// The only evidence for a node that already had a src when attached.
		noteSignal = !r.scriptSrcSeen[raw]
	}

	// Noted before the cap and resolution checks: the call is evidence of the
	// script's behaviour even when the URL is unusable.
	if noteSignal {
		r.signals.noteAPI(api)
	}
	scanned := isScannedAPI(api)
	if (scanned && r.scannedCount >= maxScannedURLs) || (!scanned && r.ranCount >= r.max) {
		return
	}
	resolved := resolveURL(r.pageURL, raw)
	if resolved == "" {
		return
	}
	if scanned {
		r.scannedCount++
	} else {
		r.ranCount++
	}
	r.urls = append(r.urls, DiscoveredURL{URL: resolved, API: api})
}

// resolveURL resolves raw against baseURL and drops the fragment. It returns
// "" if either fails to parse or the result is not http(s).
func resolveURL(baseURL, raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return ""
	}
	base, err := url.Parse(baseURL)
	if err != nil {
		return ""
	}
	resolved := base.ResolveReference(u)
	resolved.Fragment = ""
	if resolved.Scheme != "http" && resolved.Scheme != "https" {
		return ""
	}
	return resolved.String()
}

// deferredTask is work queued for a drain: the phase after a page's scripts
// have run in which the stubs fire lifecycle events and run what scripts
// deferred (timers, animation frames, XHR completions and the like). See
// DrainBrowserTasks.
type deferredTask func() error

// listener is a registered callback and the script that registered it, so
// signals fired while it runs are attributed to that script.
type listener struct {
	fn    goja.Callable
	owner string
}

// browserStubState is a session's stub state that outlives any one script:
// event listeners, queued tasks, the element tree and the DOM prototypes.
type browserStubState struct {
	runtime   *goja.Runtime
	listeners map[*goja.Object]map[string][]listener
	tasks     []deferredTask
	// lateTasks are timers of lateTimerMs or more (loaders' load timeouts,
	// such as webpack's 120 s chunk timeout). They run in the session's final
	// drain, after injected scripts have had their chance to load, as they
	// would in Chrome.
	lateTasks []deferredTask
	// cancelled holds the ids passed to clearTimeout and friends.
	cancelled      map[int64]bool
	nextID         int64
	maxTasks       int
	lifecycleFired bool
	signals        *necessityRecorder
	// wrapStyleWrites wraps an element's style object in a Proxy that notes
	// restyles. Built once per session and shared, since building it compiles JS.
	wrapStyleWrites func(*goja.Object) *goja.Object

	// elementPrototypes maps a tag to its DOM interface prototype, so element
	// stubs pass instanceof checks (see installDOMInterfaces).
	elementPrototypes map[string]*goja.Object
	htmlElementProto  *goja.Object
	// querySelector answers element.querySelector the way the document's
	// does, and onRemove is told of every element a script removes; both are
	// set by installBrowserStubs.
	querySelector func(selector string) goja.Value
	onRemove      func(el *goja.Object)

	// childLists is each element stub's children (see childList), by the
	// element as scripts hold it; parentList is the list each node is in.
	childLists map[*goja.Object]*childList
	parentList map[*goja.Object]*childList

	// dom is domBehaviourProgram's factories (see installDOMInterfaces).
	dom domFactories

	// documentView is the document as scripts hold it (see
	// newPermissiveFallback): what a lifecycle event names as its target.
	documentView *goja.Object

	// scriptElements are the script elements a page made, by resolved src, for
	// their load and error events (see fireScriptElementEvent).
	scriptElements map[string][]*goja.Object
	// scriptAttrs is each script element's attribute map, so a script the page
	// inserted can be listed among the document's script tags when it runs.
	scriptAttrs map[*goja.Object]map[string]string
}

// newBrowserStubState creates a session's stub state. onStyleWrite, if set,
// receives every value a script assigns to a style property.
func newBrowserStubState(runtime *goja.Runtime, signals *necessityRecorder, onStyleWrite func(value goja.Value)) *browserStubState {
	if signals == nil {
		signals = newNecessityRecorder()
	}
	return &browserStubState{
		runtime:    runtime,
		listeners:  make(map[*goja.Object]map[string][]listener),
		maxTasks:   1000,
		cancelled:  make(map[int64]bool),
		signals:    signals,
		childLists: make(map[*goja.Object]*childList),
		parentList: make(map[*goja.Object]*childList),

		scriptElements: make(map[string][]*goja.Object),
		scriptAttrs:    make(map[*goja.Object]map[string]string),
		wrapStyleWrites: newStyleWriteObserver(runtime, func(value goja.Value) {
			signals.note(SignalDOMStyle)
			if onStyleWrite != nil {
				onStyleWrite(value)
			}
		}),
	}
}

func (s *browserStubState) queue(task deferredTask) int64 {
	return s.queueTask(task, false)
}

// lateTimerMs is the delay from which a timer is a late task (see lateTasks).
const lateTimerMs = 10000

// queueTask queues task for the drain, or for the final drain if late, and
// returns its id for cancel. Once maxTasks tasks are waiting it queues
// nothing and returns 0.
func (s *browserStubState) queueTask(task deferredTask, late bool) int64 {
	if len(s.tasks)+len(s.lateTasks) >= s.maxTasks {
		return 0
	}
	s.nextID++
	id := s.nextID
	// The task runs during the drain, long after its script returned, so
	// the owner is captured here and restored around the call.
	owner := s.signals.current
	wrapped := func() error {
		if s.cancelled[id] {
			return nil
		}
		defer s.signals.enter(owner)()
		return task()
	}
	if late {
		s.lateTasks = append(s.lateTasks, wrapped)
	} else {
		s.tasks = append(s.tasks, wrapped)
	}
	return id
}

// cancel stops a queued task from running (clearTimeout and friends).
func (s *browserStubState) cancel(id int64) {
	if id > 0 {
		s.cancelled[id] = true
	}
}

// addEventTarget gives target addEventListener and dispatchEvent, keeping
// each listener with the script that added it. removeEventListener is a
// no-op, and a dispatched event reaches only target's own listeners.
func (s *browserStubState) addEventTarget(target *goja.Object) {
	_ = target.Set("addEventListener", func(call goja.FunctionCall) goja.Value {
		if len(call.Arguments) < 2 {
			return goja.Undefined()
		}
		fn, ok := goja.AssertFunction(call.Argument(1))
		if !ok {
			return goja.Undefined()
		}
		typ := strings.ToLower(call.Argument(0).String())
		if s.listeners[target] == nil {
			s.listeners[target] = make(map[string][]listener)
		}
		s.signals.note(SignalListener)
		s.listeners[target][typ] = append(
			s.listeners[target][typ],
			listener{fn: fn, owner: s.signals.current},
		)
		return goja.Undefined()
	})

	_ = target.Set("removeEventListener", func(goja.FunctionCall) goja.Value {
		return goja.Undefined()
	})

	_ = target.Set("dispatchEvent", func(call goja.FunctionCall) goja.Value {
		if len(call.Arguments) == 0 {
			return s.runtime.ToValue(false)
		}
		event := call.Argument(0).ToObject(s.runtime)
		_ = s.dispatch(target, event.Get("type").String(), event)
		return s.runtime.ToValue(true)
	})
}

func (s *browserStubState) dispatch(target *goja.Object, typ string, event goja.Value) []error {
	return s.dispatchUntil(target, typ, event, nil)
}

// dispatchUntil is dispatch that stops calling listeners once stop (if
// non-nil) reports true; see DrainBrowserTasks.
func (s *browserStubState) dispatchUntil(target *goja.Object, typ string, event goja.Value, stop func() bool) []error {
	var errs []error
	for _, l := range s.listeners[target][strings.ToLower(typ)] {
		if stop != nil && stop() {
			break
		}
		// Restored via defer so a panicking listener cannot leave later signals
		// attributed to its owner.
		err := func() error {
			defer s.signals.enter(l.owner)()
			_, err := l.fn(target, event)
			return err
		}()
		if err != nil {
			errs = append(errs, err)
		}
	}
	return errs
}

// callHandler calls target's on<event> property, if a script set one to a
// function, with event.
func (s *browserStubState) callHandler(target *goja.Object, property string, event *goja.Object) []error {
	handler, ok := goja.AssertFunction(target.Get(property))
	if !ok {
		return nil
	}
	if _, err := handler(target, event); err != nil {
		return []error{err}
	}
	return nil
}

// noteScriptElement records a script element by its resolved src (the URL
// registerDynamicScripts fetches) for fireScriptElementEvent.
func (s *browserStubState) noteScriptElement(scriptURL string, el *goja.Object) {
	if scriptURL == "" {
		return
	}
	for _, known := range s.scriptElements[scriptURL] {
		if known == el {
			return
		}
	}
	s.scriptElements[scriptURL] = append(s.scriptElements[scriptURL], el)
}

// fireScriptElementEvent fires typ ("load" or "error") once at the script
// elements made for scriptURL, on<typ> handler first and then listeners, as
// Chrome does. Many loaders continue only from their script's load event.
func (s *browserStubState) fireScriptElementEvent(scriptURL, typ string) []error {
	elements := s.scriptElements[scriptURL]
	delete(s.scriptElements, scriptURL)
	var errs []error
	for _, el := range elements {
		event := s.event(typ, el)
		errs = append(errs, s.callHandler(el, "on"+typ, event)...)
		errs = append(errs, s.dispatch(el, typ, event)...)
	}
	return errs
}

// event builds the minimal Event object the stubs dispatch.
func (s *browserStubState) event(typ string, target *goja.Object) *goja.Object {
	event := s.runtime.NewObject()
	_ = event.Set("type", typ)
	_ = event.Set("target", target)
	_ = event.Set("currentTarget", target)
	_ = event.Set("defaultPrevented", false)
	_ = event.Set("preventDefault", func() { _ = event.Set("defaultPrevented", true) })
	_ = event.Set("stopPropagation", func() {})
	return event
}

// DrainBrowserTasks runs one drain. A session drains once its page's scripts
// have run, and again after each round of scripts injected since (see
// PageJSSession.lifecycleDrain). The first drain fires the load lifecycle
// events (DOMContentLoaded, load, window.onload); every drain then runs the
// queued tasks, and any they queue, up to maxTasks. It stops before the next
// listener or task once stop (if non-nil) reports true. An interrupt alone
// cannot bound it: goja clears an interrupt after unwinding one top-level
// call, so a timeout ends only the current callback. final also runs the
// late tasks (see lateTasks).
func (s *browserStubState) DrainBrowserTasks(document, window *goja.Object, stop func() bool, final bool) []error {
	var errs []error
	if !s.lifecycleFired {
		s.lifecycleFired = true
		_ = document.Set("readyState", "interactive")
		// DOMContentLoaded bubbles from document to window, and much code listens
		// for it on window.
		view := document
		if s.documentView != nil {
			view = s.documentView
		}
		ready := s.event("DOMContentLoaded", view)
		errs = append(errs, s.dispatchUntil(document, "DOMContentLoaded", ready, stop)...)
		_ = ready.Set("currentTarget", window)
		errs = append(errs, s.dispatchUntil(window, "DOMContentLoaded", ready, stop)...)
		_ = document.Set("readyState", "complete")
		load := s.event("load", window)
		errs = append(errs, s.dispatchUntil(window, "load", load, stop)...)
		// window.onload = fn, the property rather than a listener.
		if stop == nil || !stop() {
			errs = append(errs, s.callHandler(window, "onload", load)...)
		}
	}

	if final {
		s.tasks = append(s.tasks, s.lateTasks...)
		s.lateTasks = nil
	}
	for count := 0; len(s.tasks) > 0 && count < s.maxTasks; count++ {
		if stop != nil && stop() {
			break
		}
		task := s.tasks[0]
		s.tasks = s.tasks[1:]
		if err := task(); err != nil {
			errs = append(errs, err)
		}
	}
	return errs
}

// newStyleWriteObserver returns a function that wraps a style object in a
// Proxy noting a restyle on every property write.
func newStyleWriteObserver(
	runtime *goja.Runtime,
	note func(value goja.Value),
) func(target *goja.Object) *goja.Object {
	factory, err := runtime.RunString(`(function (note) {
		return function wrapStyle(target) {
			return new Proxy(target, {
				set: function (t, prop, value) {
					note(value);
					return Reflect.set(t, prop, value);
				}
			});
		};
	})`)
	identity := func(target *goja.Object) *goja.Object { return target }
	if err != nil {
		// Unreachable (fixed, tested literal); fail open.
		return identity
	}
	factoryFn, ok := goja.AssertFunction(factory)
	if !ok {
		return identity
	}
	if note == nil {
		note = func(goja.Value) {}
	}
	wrapValue, err := factoryFn(goja.Undefined(), runtime.ToValue(note))
	if err != nil {
		return identity
	}
	wrapFn, ok := goja.AssertFunction(wrapValue)
	if !ok {
		return identity
	}
	return func(target *goja.Object) *goja.Object {
		result, err := wrapFn(goja.Undefined(), target)
		if err != nil {
			return target
		}
		if obj, ok := result.(*goja.Object); ok {
			return obj
		}
		return target
	}
}

// newPermissiveFallback returns wrap(obj, iface), a Proxy over obj in which
// stubbed properties behave normally, unstubbed members Chrome has on iface
// read as phantom and any other name is undefined. Assigning a function to an
// on<event> property calls noteHandler.
//
// It also returns phantom itself: a callable placeholder whose properties and
// call results are phantom again, so chained use of an unmodelled API does
// not throw. It is not thenable and converts to "".
func newPermissiveFallback(
	runtime *goja.Runtime,
	noteHandler func(),
) (wrap func(target *goja.Object, iface string) *goja.Object, phantom goja.Value) {
	factory, err := runtime.RunString(`(function (noteHandler, unmodelled) {
		var phantom;
		var phantomTarget = function () { return phantom; };
		phantom = new Proxy(phantomTarget, {
			get: function (t, prop) {
				if (prop === "then" || prop === "toJSON" || prop === Symbol.toPrimitive) {
					return undefined;
				}
				if (prop === "valueOf" || prop === "toString") {
					return function () { return ""; };
				}
				return phantom;
			}
		});
		var handlerName = /^on[a-z]+$/;
		function wrap(target, iface) {
			return new Proxy(target, {
				get: function (t, prop, receiver) {
					if (Reflect.has(t, prop)) {
						var value = Reflect.get(t, prop, receiver);
						// A Chrome member left on the interface's
						// prototype (installChromeMembers).
						if (value === phantom && typeof prop === "string") {
							unmodelled(iface, prop);
						}
						return value;
					}
					// Symbols aren't in the name list. Chrome's answer
					// is undefined for all but Symbol.toStringTag and
					// Symbol.unscopables, which no discovery depends on.
					if (typeof prop !== "string") {
						return undefined;
					}
					return unmodelled(iface, prop) ? phantom : undefined;
				},
				set: function (t, prop, value) {
					if (typeof prop === "string" && typeof value === "function" &&
						handlerName.test(prop)) {
						noteHandler();
					}
					// Three-arg Reflect.set, so the receiver is the target
					// rather than this proxy: an accessor on the target (the
					// textContent/innerHTML/src setters) then runs against
					// the target and cannot re-enter this trap. Those
					// setters ignore "this", so the narrower receiver costs
					// nothing.
					return Reflect.set(t, prop, value);
				}
			});
		}
		return {wrap: wrap, phantom: phantom};
	})`)
	identity := func(target *goja.Object, _ string) *goja.Object { return target }
	// Unreachable (fixed, tested literal); fail open to no wrapping.
	if err != nil {
		return identity, nil
	}
	// The literal above evaluates to the outer function rather than calling
	// itself, so noteHandler and unmodelled can be handed in from Go here.
	factoryFn, ok := goja.AssertFunction(factory)
	if !ok {
		return identity, nil
	}
	if noteHandler == nil {
		noteHandler = func() {}
	}
	unmodelled := func(iface, prop string) bool {
		inChrome := chromeHas(iface, prop)
		UnmodelledReads.note(iface, prop, inChrome)
		return inChrome
	}
	made, err := factoryFn(goja.Undefined(), runtime.ToValue(noteHandler), runtime.ToValue(unmodelled))
	if err != nil {
		return identity, nil
	}
	parts, ok := made.(*goja.Object)
	if !ok {
		return identity, nil
	}
	wrapFn, ok := goja.AssertFunction(parts.Get("wrap"))
	if !ok {
		return identity, nil
	}
	return func(target *goja.Object, iface string) *goja.Object {
		result, err := wrapFn(goja.Undefined(), target, runtime.ToValue(iface))
		if err != nil {
			return target
		}
		if obj, ok := result.(*goja.Object); ok {
			return obj
		}
		return target
	}, parts.Get("phantom")
}

// installBrowserStubs installs the stub browser on runtime: window,
// document, elements, timers, fetch and XHR, storage and the rest, recording
// what scripts reveal in recorder. fetchResource, if non-nil, performs the
// GET requests scripts make with fetch and XHR for real. It returns:
//
//   - drain, which runs one drain (see DrainBrowserTasks);
//   - setCurrentScript, which makes a script's element document.currentScript
//     until the returned function is called;
//   - scriptEvent, which fires load or error at the script elements made for
//     a URL (see fireScriptElementEvent).
func installBrowserStubs(
	runtime *goja.Runtime,
	recorder *urlRecorder,
	fetchResource func(rawURL string, headers map[string]string) (RealFetchResult, bool),
) (drain func(stop func() bool, final bool) []error, setCurrentScript func(script Script) func(), scriptEvent func(scriptURL, typ string) []error) {
	state := newBrowserStubState(runtime, recorder.signals, func(value goja.Value) {
		recorder.recordStyle("style", value)
	})
	window := runtime.GlobalObject()
	_ = runtime.Set("window", window)
	_ = runtime.Set("self", window)
	_ = window.Set("top", window)
	_ = window.Set("parent", window)
	_ = window.Set("frames", window)
	state.addEventTarget(window)

	// wrapPermissive is built once and shared by every document and element.
	wrapPermissive, phantom := newPermissiveFallback(runtime, func() {
		recorder.signals.note(SignalListener)
	})

	document := runtime.NewObject()
	// documentProxy is the document scripts see, as the global and as every
	// element's ownerDocument.
	documentProxy := wrapPermissive(document, chromeDocument)
	state.documentView = documentProxy
	_ = runtime.Set("document", documentProxy)
	_ = window.Set("document", documentProxy)
	state.addEventTarget(document)
	// nodeType 9 is DOCUMENT_NODE. Libraries such as jQuery/Sizzle only cache
	// their document reference when `nodeType === 9`.
	_ = document.Set("nodeType", 9)
	_ = document.Set("readyState", "loading")
	_ = document.Set("visibilityState", "visible")
	_ = document.Set("hidden", false)
	_ = document.Set("prerendering", false)
	_ = document.Set("referrer", "")
	installDocumentCookie(runtime, document)
	_ = document.Set("URL", recorder.pageURL)
	_ = document.Set("documentURI", recorder.pageURL)
	_ = document.Set("baseURI", recorder.pageURL)
	_ = document.Set("defaultView", window)
	_ = document.Set("currentScript", goja.Null())

	location := newLocationStub(runtime, recorder.pageURL, recorder)
	_ = runtime.Set("location", location)
	_ = window.Set("location", location)
	_ = document.Set("location", location)
	installURLConstructor(runtime, recorder.pageURL, installURLSearchParams(runtime))

	console := runtime.NewObject()
	noop := func(goja.FunctionCall) goja.Value { return goja.Undefined() }
	for _, method := range []string{"log", "info", "warn", "error", "debug", "trace", "assert", "group", "groupEnd", "groupCollapsed", "table", "count", "time", "timeEnd", "dir"} {
		_ = console.Set(method, noop)
	}
	// Wrapped so Chrome console methods not listed here are callable phantoms
	// rather than undefined.
	consoleProxy := wrapPermissive(console, chromeConsole)
	_ = runtime.Set("console", consoleProxy)
	_ = window.Set("console", consoleProxy)

	performance := runtime.NewObject()
	_ = performance.Set("now", func() float64 { return 0 })
	_ = performance.Set("mark", noop)
	_ = performance.Set("measure", noop)
	_ = performance.Set("getEntriesByType", func(string) *goja.Object { return runtime.NewArray() })
	_ = runtime.Set("performance", performance)
	_ = window.Set("performance", performance)

	navigator := runtime.NewObject()
	_ = navigator.Set("userAgent", NavigatorUserAgent)
	languages := make([]any, len(NavigatorLanguages))
	for i, tag := range NavigatorLanguages {
		languages[i] = tag
	}
	_ = navigator.Set("language", NavigatorLanguages[0])
	_ = navigator.Set("languages", runtime.NewArray(languages...))
	_ = navigator.Set("platform", "Linux x86_64")
	_ = navigator.Set("cookieEnabled", true)
	_ = navigator.Set("onLine", true)
	installServiceWorkerStub(runtime, navigator)
	_ = runtime.Set("navigator", navigator)
	_ = window.Set("navigator", navigator)

	installWorkerGlobalScopeStub(runtime)
	installDOMInterfaces(runtime, state, phantom)
	if state.dom.doctype != nil {
		if doctype, err := state.dom.doctype(goja.Undefined()); err == nil {
			_ = document.Set("doctype", doctype)
		}
	}
	if proto, ok := runtime.Get("HTMLDocument").(*goja.Object); ok {
		if prototype, ok := proto.Get("prototype").(*goja.Object); ok {
			_ = document.SetPrototype(prototype)
		}
	}
	installCustomElementsStub(runtime, window, state)

	storage := newStorageStub(runtime)
	sessionStorage := newStorageStub(runtime)
	_ = runtime.Set("localStorage", storage)
	_ = runtime.Set("sessionStorage", sessionStorage)
	_ = window.Set("localStorage", storage)
	_ = window.Set("sessionStorage", sessionStorage)

	screen := runtime.NewObject()
	_ = screen.Set("width", ViewportWidth)
	_ = screen.Set("height", ViewportHeight)
	_ = screen.Set("availWidth", ViewportWidth)
	_ = screen.Set("availHeight", ViewportHeight)
	_ = window.Set("screen", screen)
	_ = window.Set("innerWidth", ViewportWidth)
	_ = window.Set("innerHeight", ViewportHeight)
	_ = window.Set("devicePixelRatio", DevicePixelRatio)

	installEventConstructors(runtime)
	installSchedulingStubs(runtime, window, state)
	installIdleAndMessageStubs(runtime, window, state, recorder.pageURL)
	installObserverAndCodecStubs(runtime)
	installHistoryStub(runtime, window)
	installBase64Stubs(runtime, window)
	installLegacyDateMethods(runtime)
	installMatchMedia(runtime, window, state)
	installFetchStubs(runtime, recorder, fetchResource)
	installXHRStub(runtime, recorder, state, fetchResource)

	dataLayer := runtime.NewArray()
	_ = runtime.Set("dataLayer", dataLayer)
	_ = window.Set("dataLayer", dataLayer)

	cache := make(map[string]*goja.Object)
	var makeTextualElement func(tag string, initialText string) *goja.Object

	makeElement := func(tag string) *goja.Object {
		return makeTextualElement(tag, "")
	}

	makeTextualElement = func(tag string, initialText string) *goja.Object {
		el := newElementStub(runtime, tag, recorder, state, wrapPermissive, initialText, nil)
		_ = el.Set("ownerDocument", documentProxy)
		return el
	}
	htmlEl := makeElement("html")
	headEl := makeElement("head")
	bodyEl := makeElement("body")
	existingScript := makeElement("script")
	state.childLists[htmlEl].add(headEl)
	state.childLists[htmlEl].add(bodyEl)
	_ = existingScript.Set("parentNode", headEl)
	cache["html"], cache["head"], cache["body"], cache["script"] = htmlEl, headEl, bodyEl, existingScript

	_ = document.Set("documentElement", htmlEl)
	_ = document.Set("head", headEl)
	_ = document.Set("body", bodyEl)
	_ = document.Set("createElement", func(tag string) *goja.Object { return makeElement(tag) })

	// document.implementation.createHTMLDocument() is common in feature
	// detection and fragment parsing. It returns a detached document with its
	// own html, head and body.
	implementation := runtime.NewObject()
	_ = implementation.Set("createHTMLDocument", func(call goja.FunctionCall) goja.Value {
		fakeDoc := runtime.NewObject()
		fakeHTML := makeElement("html")
		fakeHead := makeElement("head")
		fakeBody := makeElement("body")
		state.childLists[fakeHTML].add(fakeHead)
		state.childLists[fakeHTML].add(fakeBody)
		_ = fakeDoc.Set("documentElement", fakeHTML)
		_ = fakeDoc.Set("head", fakeHead)
		_ = fakeDoc.Set("body", fakeBody)
		_ = fakeDoc.Set("createElement", func(tag string) *goja.Object { return makeElement(tag) })
		return fakeDoc
	})
	_ = document.Set("implementation", implementation)
	_ = document.Set("createTextNode", func(text string) *goja.Object {
		return makeTextualElement("#text", text)
	})
	_ = document.Set("createComment", func(text string) *goja.Object {
		return makeTextualElement("#comment", text)
	})
	_ = document.Set("createDocumentFragment", func() *goja.Object {
		return makeElement("#document-fragment")
	})
	// currentScriptEl is the running script's element (see setCurrentScript),
	// listed last among scripts for loaders that take scripts[scripts.length-1]
	// as their own tag.
	var currentScriptEl *goja.Object
	// scriptTags holds every script that has run, in order, with its tag
	// attributes, as <script> tags stay in a browser's document.
	var scriptTags []scriptTag
	_ = document.Set("getElementsByTagName", func(tag string) *goja.Object {
		key := strings.ToLower(tag)
		if key == "script" && currentScriptEl != nil {
			return runtime.NewArray(cache["script"], currentScriptEl)
		}
		if el := cache[key]; el != nil {
			return runtime.NewArray(el)
		}
		// Other tags get a placeholder element parented to <body>.
		el := makeElement(key)
		_ = el.Set("parentNode", bodyEl)
		cache[key] = el
		return runtime.NewArray(el)
	})
	// placeholder returns the stand-in for an element the page presumably has:
	// the same one per key, parented to <body> so el.parentNode.removeChild(el)
	// works. Once removed, lookups find nothing, so "while (lookup()) remove"
	// loops end.
	placeholderKeys := map[*goja.Object]string{}
	removedKeys := map[string]bool{}
	placeholder := func(key, tag, id, class string) goja.Value {
		if el, ok := cache[key]; ok {
			return el
		}
		if removedKeys[key] {
			return goja.Null()
		}
		el := makeElement(tag)
		if id != "" {
			_ = el.Set("id", id)
		}
		if class != "" {
			_ = el.Set("className", class)
		}
		_ = el.Set("parentNode", bodyEl)
		cache[key] = el
		placeholderKeys[el] = key
		return el
	}
	state.onRemove = func(el *goja.Object) {
		if key, ok := placeholderKeys[el]; ok {
			delete(cache, key)
			delete(placeholderKeys, el)
			removedKeys[key] = true
		}
	}
	_ = document.Set("getElementById", func(id string) goja.Value {
		return placeholder("#"+id, "div", id, "")
	})
	querySelector := func(selector string) goja.Value {
		if el, ok := cache[selector]; ok {
			return el
		}
		// [id="x"] is #x: the same element getElementById answers.
		if id, ok := idSelector(selector); ok {
			return placeholder("#"+id, "div", id, "")
		}
		if match, ok := parseScriptSelector(selector); ok {
			for _, tag := range scriptTags {
				if match(tag.attrs) {
					return tag.el
				}
			}
			return goja.Null()
		}
		if tag, id, class, ok := placeholderTag(selector); ok {
			return placeholder(selector, tag, id, class)
		}
		return goja.Null()
	}
	state.querySelector = querySelector
	_ = document.Set("querySelector", querySelector)
	_ = document.Set("querySelectorAll", func(selector string) *goja.Object {
		if el, ok := cache[selector]; ok {
			return state.nodeList(el)
		}
		// An id names at most one element, so this is getElementById's answer
		// as a list. Other misses stay empty: pages parse every match of a
		// selector such as script[type="application/json"], and a made-up
		// element would make that parse throw.
		if id, ok := idSelector(selector); ok {
			if el, ok := placeholder("#"+id, "div", id, "").(*goja.Object); ok {
				return state.nodeList(el)
			}
			return state.nodeList()
		}
		if match, ok := parseScriptSelector(selector); ok {
			var found []interface{}
			for _, tag := range scriptTags {
				if match(tag.attrs) {
					found = append(found, tag.el)
				}
			}
			return state.nodeList(found...)
		}
		return state.nodeList()
	})
	// What is written is also kept as markup (see ScriptMarkup), which
	// finds the relative and unquoted URLs the quoted-URL scan misses.
	write := func(markup string) {
		for _, candidate := range extractQuotedHTTPURLs(markup) {
			recorder.record(candidate, "document.write")
		}
		recorder.recordMarkup(MarkupHTML, "document.write", markup)
	}
	_ = document.Set("write", write)
	_ = document.Set("writeln", write)

	_ = window.Set("getComputedStyle", func(*goja.Object) *goja.Object {
		style := runtime.NewObject()
		_ = style.Set("display", "block")
		_ = style.Set("visibility", "visible")
		_ = style.Set("getPropertyValue", func(string) string { return "" })
		return style
	})

	_ = runtime.Set("Image", func(goja.ConstructorCall) *goja.Object {
		return makeElement("img")
	})
	// new Audio(url) is an <audio> element with that src, as in Chrome.
	_ = runtime.Set("Audio", func(call goja.ConstructorCall) *goja.Object {
		el := makeElement("audio")
		if src := call.Argument(0); !goja.IsUndefined(src) && !goja.IsNull(src) {
			if setAttribute, ok := goja.AssertFunction(el.Get("setAttribute")); ok {
				_, _ = setAttribute(el, runtime.ToValue("src"), src)
			}
		}
		return el
	})
	// new Option(text, value, defaultSelected, selected) is an <option>
	// element, used to build select menus.
	_ = runtime.Set("Option", func(call goja.ConstructorCall) *goja.Object {
		el := makeElement("option")
		text, value := "", ""
		if arg := call.Argument(0); !goja.IsUndefined(arg) {
			text = arg.String()
		}
		value = text
		if arg := call.Argument(1); !goja.IsUndefined(arg) {
			value = arg.String()
		}
		_ = el.Set("text", text)
		_ = el.Set("textContent", text)
		_ = el.Set("value", value)
		_ = el.Set("defaultSelected", call.Argument(2).ToBoolean())
		_ = el.Set("selected", call.Argument(3).ToBoolean())
		return el
	})
	_ = runtime.Set("CSSStyleSheet", func(goja.ConstructorCall) *goja.Object {
		return newStyleSheetStub(runtime, recorder)
	})

	installJQueryStub(runtime, window)
	installDynamicImportStub(runtime, recorder)
	installMutationObserverStub(runtime)
	installIntersectionObserverStub(runtime, state)
	installIntlStub(runtime)
	installCryptoStub(runtime, window)

	drain = func(stop func() bool, final bool) []error {
		return state.DrainBrowserTasks(document, window, stop, final)
	}
	scriptEvent = state.fireScriptElementEvent

	// currentScript carries the running script's tag attributes (Script.Attrs),
	// since loaders configure themselves from their tag (e.g. data-* IDs).
	setCurrentScript = func(script Script) func() {
		// A script the page inserted runs with the element it made as
		// currentScript, carrying whatever the page set on it: OneTrust's
		// stub, for example, reads data-domain-script there.
		if len(script.Attrs) == 0 && script.ScriptURL != "" {
			if made := state.scriptElements[script.ScriptURL]; len(made) > 0 {
				el := made[len(made)-1]
				// As a tag in the document from now on: loaders look themselves
				// up again by id or selector. Pages also set id and src as
				// properties, which the attribute map does not see.
				tagAttrs := map[string]string{}
				for name, value := range state.scriptAttrs[el] {
					tagAttrs[name] = value
				}
				for _, name := range []string{"id", "src"} {
					if value := el.Get(name); tagAttrs[name] == "" && value != nil && !goja.IsUndefined(value) && value.String() != "" {
						tagAttrs[name] = value.String()
					}
				}
				if id := tagAttrs["id"]; id != "" {
					cache["#"+id] = el
				}
				scriptTags = append(scriptTags, scriptTag{el: el, attrs: tagAttrs})
				currentScriptEl = el
				_ = document.Set("currentScript", el)
				return func() {
					currentScriptEl = nil
					_ = document.Set("currentScript", goja.Null())
				}
			}
		}
		attrs := make(map[string]string, len(script.Attrs)+1)
		for name, value := range script.Attrs {
			attrs[strings.ToLower(name)] = value
		}
		delete(attrs, "src")
		if script.Kind == ExternalScript && script.ScriptURL != "" {
			// Absolute, as currentScript.src is in a browser: chunk loaders
			// compute their base path from it.
			attrs["src"] = script.ScriptURL
		}
		el := newElementStub(runtime, "script", recorder, state, wrapPermissive, "", attrs)
		_ = el.Set("ownerDocument", documentProxy)
		_ = el.Set("parentNode", headEl)
		_, isAsync := attrs["async"]
		_, isDefer := attrs["defer"]
		_ = el.Set("async", isAsync)
		_ = el.Set("defer", isDefer)
		scriptType := attrs["type"]
		if scriptType == "" {
			scriptType = "text/javascript"
		}
		_ = el.Set("type", scriptType)
		// Script tags stay in the document, and loaders look them up by id again
		// from later callbacks.
		if id := attrs["id"]; id != "" {
			cache["#"+id] = el
		}
		scriptTags = append(scriptTags, scriptTag{el: el, attrs: attrs})
		currentScriptEl = el
		_ = document.Set("currentScript", el)
		return func() {
			currentScriptEl = nil
			_ = document.Set("currentScript", goja.Null())
		}
	}

	// Last, so a global any stub defines is found before a placeholder.
	installChromeGlobalMembers(window, phantom)
	installChromeGlobals(runtime, window, phantom)
	installChromeDescriptors(runtime, phantom)

	return drain, setCurrentScript, scriptEvent
}

// installDynamicImportStub backs neutralizeDynamicImports: it records the
// specifier as a discovered URL and returns a promise resolved with an empty
// module namespace, so `.then(m => ...)` chains don't throw.
func installDynamicImportStub(runtime *goja.Runtime, recorder *urlRecorder) {
	_ = runtime.Set("__leapfrogDynamicImport", func(call goja.FunctionCall) goja.Value {
		if len(call.Arguments) > 0 {
			recorder.record(call.Argument(0).String(), "dynamic-import")
		}
		module := runtime.NewObject()
		_ = module.Set("default", goja.Undefined())
		return resolvedPromise(runtime, module)
	})
}

// installServiceWorkerStub adds a no-op navigator.serviceWorker whose ready
// promise resolves to a registration stub with the methods sites call on it
// (update, unregister, addEventListener, setCacheBreakers).
func installServiceWorkerStub(runtime *goja.Runtime, navigator *goja.Object) {
	registration := runtime.NewObject()
	_ = registration.Set("scope", "/")
	_ = registration.Set("active", goja.Null())
	_ = registration.Set("waiting", goja.Null())
	_ = registration.Set("installing", goja.Null())
	_ = registration.Set("update", func() goja.Value { return resolvedPromise(runtime, goja.Undefined()) })
	_ = registration.Set("unregister", func() goja.Value { return resolvedPromise(runtime, true) })
	_ = registration.Set("addEventListener", func(goja.FunctionCall) goja.Value { return goja.Undefined() })
	_ = registration.Set("setCacheBreakers", func(goja.FunctionCall) goja.Value { return goja.Undefined() })

	sw := runtime.NewObject()
	_ = sw.Set("controller", goja.Null())
	_ = sw.Set("ready", resolvedPromise(runtime, registration))
	_ = sw.Set("register", func(goja.FunctionCall) goja.Value { return resolvedPromise(runtime, registration) })
	_ = sw.Set("getRegistration", func(goja.FunctionCall) goja.Value { return resolvedPromise(runtime, goja.Undefined()) })
	_ = sw.Set("getRegistrations", func(goja.FunctionCall) goja.Value { return resolvedPromise(runtime, runtime.NewArray()) })
	_ = sw.Set("addEventListener", func(goja.FunctionCall) goja.Value { return goja.Undefined() })
	_ = sw.Set("setCacheBreakers", func(goja.FunctionCall) goja.Value { return goja.Undefined() })
	_ = navigator.Set("serviceWorker", sw)
}

// installWorkerGlobalScopeStub defines WorkerGlobalScope so "am I in a
// worker" instanceof checks evaluate to false instead of throwing.
func installWorkerGlobalScopeStub(runtime *goja.Runtime) {
	_ = runtime.Set("WorkerGlobalScope", func(goja.ConstructorCall) *goja.Object {
		return runtime.NewObject()
	})
}

// domInterfacesProgram defines the DOM interface objects (EventTarget, Node,
// Element, HTMLElement, ...) with Chrome's prototype chain, and returns their
// prototypes by interface name.
var domInterfacesProgram = goja.MustCompile("dom-interfaces", `(function (g) {
	var protos = {};
	function def(name, parent) {
		var C = function () {};
		if (parent) {
			C.prototype = Object.create(parent.prototype);
			Object.setPrototypeOf(C, parent);
		}
		Object.defineProperty(C.prototype, "constructor", {value: C, writable: true, configurable: true});
		Object.defineProperty(C, "name", {value: name});
		g[name] = C;
		protos[name] = C.prototype;
		return C;
	}
	var Node = def("Node", def("EventTarget"));
	def("Attr", Node);
	def("DocumentType", Node);
	def("NodeList");
	def("HTMLCollection");
	def("DOMTokenList");
	var types = {ELEMENT_NODE: 1, ATTRIBUTE_NODE: 2, TEXT_NODE: 3, CDATA_SECTION_NODE: 4,
		PROCESSING_INSTRUCTION_NODE: 7, COMMENT_NODE: 8, DOCUMENT_NODE: 9,
		DOCUMENT_TYPE_NODE: 10, DOCUMENT_FRAGMENT_NODE: 11};
	for (var k in types) {
		Node[k] = types[k];
		Node.prototype[k] = types[k];
	}
	var Element = def("Element", Node);
	var HTMLElement = def("HTMLElement", Element);
	var CharacterData = def("CharacterData", Node);
	def("Text", CharacterData);
	def("Comment", CharacterData);
	def("ShadowRoot", def("DocumentFragment", Node));
	def("HTMLDocument", def("Document", Node));
	def("SVGElement", Element);
	var media = def("HTMLMediaElement", HTMLElement);
	def("HTMLVideoElement", media);
	def("HTMLAudioElement", media);
	["Anchor", "Area", "Base", "Body", "BR", "Button", "Canvas", "Data", "DataList",
		"Details", "Dialog", "Div", "DList", "Embed", "FieldSet", "Form", "Heading", "Head",
		"HR", "Html", "IFrame", "Image", "Input", "Label", "Legend", "LI", "Link", "Map",
		"Menu", "Meta", "Meter", "Object", "OList", "OptGroup", "Option", "Output",
		"Paragraph", "Picture", "Pre", "Progress", "Quote", "Script", "Select", "Slot",
		"Source", "Span", "Style", "Table", "TableCell", "TableRow", "TableSection",
		"Template", "TextArea", "Time", "Title", "Track", "UList", "Unknown"
	].forEach(function (n) { def("HTML" + n + "Element", HTMLElement); });
	return protos;
})`, false)

// tagInterfaces names the interface of the tags whose interface is not
// HTMLElement itself.
var tagInterfaces = map[string]string{
	"a": "HTMLAnchorElement", "area": "HTMLAreaElement", "audio": "HTMLAudioElement",
	"base": "HTMLBaseElement", "blockquote": "HTMLQuoteElement", "body": "HTMLBodyElement",
	"br": "HTMLBRElement", "button": "HTMLButtonElement", "canvas": "HTMLCanvasElement",
	"data": "HTMLDataElement", "datalist": "HTMLDataListElement", "details": "HTMLDetailsElement",
	"dialog": "HTMLDialogElement", "div": "HTMLDivElement", "dl": "HTMLDListElement",
	"embed": "HTMLEmbedElement", "fieldset": "HTMLFieldSetElement", "form": "HTMLFormElement",
	"h1": "HTMLHeadingElement", "h2": "HTMLHeadingElement", "h3": "HTMLHeadingElement",
	"h4": "HTMLHeadingElement", "h5": "HTMLHeadingElement", "h6": "HTMLHeadingElement",
	"head": "HTMLHeadElement", "hr": "HTMLHRElement", "html": "HTMLHtmlElement",
	"iframe": "HTMLIFrameElement", "img": "HTMLImageElement", "input": "HTMLInputElement",
	"label": "HTMLLabelElement", "legend": "HTMLLegendElement", "li": "HTMLLIElement",
	"link": "HTMLLinkElement", "map": "HTMLMapElement", "menu": "HTMLMenuElement",
	"meta": "HTMLMetaElement", "meter": "HTMLMeterElement", "object": "HTMLObjectElement",
	"ol": "HTMLOListElement", "optgroup": "HTMLOptGroupElement", "option": "HTMLOptionElement",
	"output": "HTMLOutputElement", "p": "HTMLParagraphElement", "picture": "HTMLPictureElement",
	"pre": "HTMLPreElement", "progress": "HTMLProgressElement", "q": "HTMLQuoteElement",
	"script": "HTMLScriptElement", "select": "HTMLSelectElement", "slot": "HTMLSlotElement",
	"source": "HTMLSourceElement", "span": "HTMLSpanElement", "style": "HTMLStyleElement",
	"table": "HTMLTableElement", "td": "HTMLTableCellElement", "th": "HTMLTableCellElement",
	"tr": "HTMLTableRowElement", "thead": "HTMLTableSectionElement",
	"tbody": "HTMLTableSectionElement", "tfoot": "HTMLTableSectionElement",
	"template": "HTMLTemplateElement", "textarea": "HTMLTextAreaElement",
	"time": "HTMLTimeElement", "title": "HTMLTitleElement", "track": "HTMLTrackElement",
	"ul": "HTMLUListElement", "video": "HTMLVideoElement", "svg": "SVGElement",
	"#text": "Text", "#comment": "Comment", "#document-fragment": "DocumentFragment",
}

// installDOMInterfaces runs domInterfacesProgram, puts Chrome's members on
// its prototypes as phantoms (installChromeMembers), and keeps the
// prototypes an element stub takes by its tag (see prototypeFor).
func installDOMInterfaces(runtime *goja.Runtime, state *browserStubState, phantom goja.Value) {
	value, err := runtime.RunProgram(domInterfacesProgram)
	if err != nil {
		return
	}
	define, ok := goja.AssertFunction(value)
	if !ok {
		return
	}
	result, err := define(goja.Undefined(), runtime.GlobalObject())
	if err != nil {
		return
	}
	protos, ok := result.(*goja.Object)
	if !ok {
		return
	}
	installChromeMembers(protos, phantom)
	state.dom = installDOMBehaviour(runtime)
	state.elementPrototypes = make(map[string]*goja.Object)
	for tag, name := range tagInterfaces {
		if proto, ok := protos.Get(name).(*goja.Object); ok {
			state.elementPrototypes[tag] = proto
		}
	}
	state.htmlElementProto, _ = protos.Get("HTMLElement").(*goja.Object)
}

// prototypeFor is the DOM interface prototype for an element of tag
// (HTMLElement's for a tag tagInterfaces does not list), or nil before
// installDOMInterfaces has run.
func (s *browserStubState) prototypeFor(tag string) *goja.Object {
	if proto, ok := s.elementPrototypes[tag]; ok {
		return proto
	}
	return s.htmlElementProto
}

// idSelector reports the id a selector names when it names nothing else:
// #x, or the attribute form [id="x"] (quoted or not).
func idSelector(selector string) (string, bool) {
	selector = strings.TrimSpace(selector)
	isIdent := func(id string) bool {
		return id != "" && !strings.ContainsAny(id, " \t\n.#[]:>+~,*()'\"\\")
	}
	if strings.HasPrefix(selector, "#") && isIdent(selector[1:]) {
		return selector[1:], true
	}
	if strings.HasPrefix(selector, "[id=") && strings.HasSuffix(selector, "]") {
		id := strings.TrimSpace(selector[len("[id=") : len(selector)-1])
		if n := len(id); n >= 2 && (id[0] == '"' || id[0] == '\'') && id[n-1] == id[0] {
			id = id[1 : n-1]
		}
		if isIdent(id) {
			return id, true
		}
	}
	return "", false
}

// placeholderTag reports whether document.querySelector answers selector
// with a placeholder element (see installBrowserStubs), and the element's
// tag, id and class from the selector's last compound. Only plain tag, id
// and class lookups, such as for a framework's mount point, get one.
// Selectors that test whether something exists (attributes, pseudo-classes,
// lists, or tags such as script, link and meta) do not, so a loader checking
// for its own tag still injects it.
func placeholderTag(selector string) (tag, id, class string, ok bool) {
	selector = strings.TrimSpace(selector)
	if selector == "" || strings.ContainsAny(selector, "[:,*()\\") {
		return "", "", "", false
	}
	compounds := strings.FieldsFunc(selector, func(r rune) bool {
		return r == ' ' || r == '\t' || r == '\n' || r == '>' || r == '+' || r == '~'
	})
	if len(compounds) == 0 {
		return "", "", "", false
	}
	last := compounds[len(compounds)-1]
	end := strings.IndexAny(last, ".#")
	if end < 0 {
		end = len(last)
	}
	tag = strings.ToLower(last[:end])
	var classes []string
	for _, part := range strings.FieldsFunc(last[end:], func(r rune) bool { return r == '.' || r == '#' }) {
		if strings.Contains(last[end:], "#"+part) && id == "" {
			id = part
		} else {
			classes = append(classes, part)
		}
	}
	switch tag {
	case "":
		tag = "div"
	case "script", "link", "meta", "style", "noscript", "template", "iframe", "frame",
		"object", "embed", "base", "title", "source", "track", "html", "head", "body":
		return "", "", "", false
	}
	return tag, id, strings.Join(classes, " "), true
}

// scriptTag is a <script> in the stub document: its element and the tag
// attributes script selectors match against (see parseScriptSelector).
type scriptTag struct {
	el    *goja.Object
	attrs map[string]string
}

// childList is an element stub's children in order, with the parentNode and
// sibling links between them, so firstChild, lastChild and hasChildNodes()
// answer as in Chrome.
type childList struct {
	state *browserStubState
	owner *goja.Object // the element, as scripts hold it
	nodes []*goja.Object
	sync  func() // republishes the element's children and childNodes
}

func (l *childList) first() goja.Value {
	if len(l.nodes) == 0 {
		return goja.Null()
	}
	return l.nodes[0]
}

func (l *childList) last() goja.Value {
	if len(l.nodes) == 0 {
		return goja.Null()
	}
	return l.nodes[len(l.nodes)-1]
}

// add appends node, taking it out of the list it was in.
func (l *childList) add(node *goja.Object) {
	if old := l.state.parentList[node]; old != nil {
		old.remove(node)
	}
	_ = node.Set("parentNode", l.owner)
	_ = node.Set("nextSibling", goja.Null())
	_ = node.Set("previousSibling", l.last())
	if prev, ok := l.last().(*goja.Object); ok {
		_ = prev.Set("nextSibling", node)
	}
	l.nodes = append(l.nodes, node)
	l.state.parentList[node] = l
	l.sync()
}

// remove takes node out, mending its neighbours' links, and reports whether
// it was there. Its parentNode is the caller's to clear.
func (l *childList) remove(node *goja.Object) bool {
	for i, n := range l.nodes {
		if n != node {
			continue
		}
		var prev, next goja.Value = goja.Null(), goja.Null()
		if i > 0 {
			prev = l.nodes[i-1]
		}
		if i+1 < len(l.nodes) {
			next = l.nodes[i+1]
		}
		if p, ok := prev.(*goja.Object); ok {
			_ = p.Set("nextSibling", next)
		}
		if n, ok := next.(*goja.Object); ok {
			_ = n.Set("previousSibling", prev)
		}
		_ = node.Set("previousSibling", goja.Null())
		_ = node.Set("nextSibling", goja.Null())
		l.nodes = append(l.nodes[:i], l.nodes[i+1:]...)
		delete(l.state.parentList, node)
		l.sync()
		return true
	}
	return false
}

// clear detaches every child.
func (l *childList) clear() {
	for _, node := range l.nodes {
		_ = node.Set("parentNode", goja.Null())
		_ = node.Set("previousSibling", goja.Null())
		_ = node.Set("nextSibling", goja.Null())
		delete(l.state.parentList, node)
	}
	l.nodes = l.nodes[:0]
	l.sync()
}

// leadingMarkupTag finds the first tag in markup written to an element. The
// element that tag opens, which a browser would make the first child, stands
// in for everything the markup would parse into.
var leadingMarkupTag = regexp.MustCompile(`^\s*<([a-zA-Z][a-zA-Z0-9-]*)`)

// parseScriptSelector parses a selector for a script by its id (script#id)
// or by one attribute -- script[name], script[name=value], or with ~= |= ^=
// $= *=, the value bare or quoted -- into a test of a tag's attributes. ok is
// false for any other selector. A src is matched as the session keeps it,
// absolute.
func parseScriptSelector(selector string) (match func(attrs map[string]string) bool, ok bool) {
	selector = strings.TrimSpace(selector)
	// script#id, as OpenCMP's stub finds its own tag.
	if len(selector) > len("script#") && strings.EqualFold(selector[:7], "script#") &&
		!strings.ContainsAny(selector[7:], " .#[]:>+~,") {
		id := selector[7:]
		return func(attrs map[string]string) bool { return attrs["id"] == id }, true
	}
	if len(selector) < len("script[a]") || !strings.EqualFold(selector[:7], "script[") ||
		!strings.HasSuffix(selector, "]") {
		return nil, false
	}
	inner := strings.TrimSpace(selector[7 : len(selector)-1])
	if strings.ContainsAny(inner, "[]") {
		return nil, false
	}
	opAt := strings.IndexAny(inner, "~|^$*=")
	if opAt < 0 {
		name := strings.ToLower(inner)
		return func(attrs map[string]string) bool { _, has := attrs[name]; return has }, name != ""
	}
	name := strings.ToLower(strings.TrimSpace(inner[:opAt]))
	op := "="
	rest := inner[opAt:]
	if rest[0] != '=' {
		if len(rest) < 2 || rest[1] != '=' {
			return nil, false
		}
		op = rest[:2]
		rest = rest[2:]
	} else {
		rest = rest[1:]
	}
	value := strings.TrimSpace(rest)
	if n := len(value); n >= 2 && (value[0] == '"' || value[0] == '\'') && value[n-1] == value[0] {
		value = value[1 : n-1]
	} else if strings.ContainsAny(value, "'\" ") {
		return nil, false
	}
	if name == "" {
		return nil, false
	}
	test := map[string]func(string) bool{
		"=":  func(v string) bool { return v == value },
		"~=": func(v string) bool { return value != "" && slices.Contains(strings.Fields(v), value) },
		"|=": func(v string) bool { return v == value || strings.HasPrefix(v, value+"-") },
		"^=": func(v string) bool { return value != "" && strings.HasPrefix(v, value) },
		"$=": func(v string) bool { return value != "" && strings.HasSuffix(v, value) },
		"*=": func(v string) bool { return value != "" && strings.Contains(v, value) },
	}[op]
	return func(attrs map[string]string) bool {
		v, has := attrs[name]
		return has && test(v)
	}, true
}

// installIdleAndMessageStubs adds requestIdleCallback, run in the drain like
// a timer with a deadline that always has time left, and window.postMessage,
// which delivers a "message" event to window's listeners in the drain.
func installIdleAndMessageStubs(runtime *goja.Runtime, window *goja.Object, state *browserStubState, pageURL string) {
	requestIdleCallback := func(call goja.FunctionCall) goja.Value {
		fn, ok := goja.AssertFunction(call.Argument(0))
		if !ok {
			return runtime.ToValue(0)
		}
		state.signals.note(SignalDeferredWork)
		deadline := runtime.NewObject()
		_ = deadline.Set("didTimeout", false)
		_ = deadline.Set("timeRemaining", func() float64 { return 50 })
		id := state.queue(func() error {
			_, err := fn(window, deadline)
			return err
		})
		return runtime.ToValue(id)
	}
	_ = runtime.Set("requestIdleCallback", requestIdleCallback)
	_ = runtime.Set("cancelIdleCallback", func(int64) {})
	_ = window.Set("requestIdleCallback", requestIdleCallback)
	_ = window.Set("cancelIdleCallback", runtime.Get("cancelIdleCallback"))

	origin := ""
	if u, err := url.Parse(pageURL); err == nil && u.Host != "" {
		origin = u.Scheme + "://" + u.Host
	}
	_ = window.Set("postMessage", func(call goja.FunctionCall) goja.Value {
		data := call.Argument(0)
		state.queue(func() error {
			event := state.event("message", window)
			_ = event.Set("data", data)
			_ = event.Set("origin", origin)
			_ = event.Set("source", window)
			if errs := state.dispatchUntil(window, "message", event, nil); len(errs) > 0 {
				return errs[0]
			}
			return nil
		})
		return goja.Undefined()
	})
}

// observerAndCodecProgram adds ResizeObserver and PerformanceObserver, which
// never report anything (as MutationObserver here), and a UTF-8
// TextEncoder/TextDecoder.
var observerAndCodecProgram = goja.MustCompile("observers-and-codecs", `(function (g) {
	function observer() {
		return function (callback) {
			this.observe = function () {};
			this.unobserve = function () {};
			this.disconnect = function () {};
			this.takeRecords = function () { return []; };
		};
	}
	if (typeof g.ResizeObserver === "undefined") g.ResizeObserver = observer();
	if (typeof g.PerformanceObserver === "undefined") {
		g.PerformanceObserver = observer();
		g.PerformanceObserver.supportedEntryTypes = [];
	}
	if (typeof g.TextEncoder === "undefined") {
		g.TextEncoder = function () {
			this.encoding = "utf-8";
			this.encode = function (s) {
				var bytes = unescape(encodeURIComponent(s === undefined ? "" : String(s)));
				var out = new Uint8Array(bytes.length);
				for (var i = 0; i < bytes.length; i++) out[i] = bytes.charCodeAt(i);
				return out;
			};
		};
	}
	if (typeof g.TextDecoder === "undefined") {
		g.TextDecoder = function (label) {
			this.encoding = label || "utf-8";
			this.decode = function (buf) {
				if (buf === undefined) return "";
				var bytes = buf instanceof ArrayBuffer ? new Uint8Array(buf) :
					new Uint8Array(buf.buffer || buf, buf.byteOffset || 0, buf.byteLength === undefined ? buf.length : buf.byteLength);
				var s = "";
				for (var i = 0; i < bytes.length; i++) s += String.fromCharCode(bytes[i]);
				try { return decodeURIComponent(escape(s)); } catch (e) { return s; }
			};
		};
	}
})`, false)

func installObserverAndCodecStubs(runtime *goja.Runtime) {
	value, err := runtime.RunProgram(observerAndCodecProgram)
	if err != nil {
		return
	}
	if install, ok := goja.AssertFunction(value); ok {
		_, _ = install(goja.Undefined(), runtime.GlobalObject())
	}
}

// installHistoryStub adds window.history. pushState and replaceState keep
// the state they are given and navigate nowhere.
func installHistoryStub(runtime *goja.Runtime, window *goja.Object) {
	history := runtime.NewObject()
	_ = history.Set("length", 1)
	_ = history.Set("state", goja.Null())
	_ = history.Set("scrollRestoration", "auto")
	setState := func(call goja.FunctionCall) goja.Value {
		_ = history.Set("state", call.Argument(0))
		return goja.Undefined()
	}
	_ = history.Set("pushState", setState)
	_ = history.Set("replaceState", setState)
	for _, name := range []string{"back", "forward", "go"} {
		_ = history.Set(name, func() {})
	}
	_ = runtime.Set("history", history)
	_ = window.Set("history", history)
}

// installCustomElementsStub adds a no-op window.customElements; define only
// notes that the script registered a component.
func installCustomElementsStub(
	runtime *goja.Runtime,
	window *goja.Object,
	state *browserStubState,
) {
	customElements := runtime.NewObject()
	_ = customElements.Set("define", func(goja.FunctionCall) goja.Value {
		state.signals.note(SignalComponentDefine)
		return goja.Undefined()
	})
	_ = customElements.Set("get", func(goja.FunctionCall) goja.Value { return goja.Undefined() })
	_ = customElements.Set("whenDefined", func(goja.FunctionCall) goja.Value {
		return resolvedPromise(runtime, goja.Undefined())
	})
	_ = runtime.Set("customElements", customElements)
	_ = window.Set("customElements", customElements)
}

// newLocationStub builds window.location for pageURL. Nothing navigates: a
// URL set as href or passed to assign or replace is recorded as discovered,
// and only an href write changes what location reports.
func newLocationStub(runtime *goja.Runtime, pageURL string, recorder *urlRecorder) *goja.Object {
	location := runtime.NewObject()
	current := pageURL
	applyURLFields(location, current)
	_ = location.DefineAccessorProperty(
		"href",
		runtime.ToValue(func(goja.FunctionCall) goja.Value { return runtime.ToValue(current) }),
		runtime.ToValue(func(call goja.FunctionCall) goja.Value {
			if len(call.Arguments) > 0 {
				current = resolveAgainst(pageURL, call.Argument(0).String())
				recorder.record(current, "location.href")
				applyURLFields(location, current)
			}
			return goja.Undefined()
		}),
		goja.FLAG_TRUE,
		goja.FLAG_TRUE,
	)
	_ = location.Set("assign", func(raw string) { recorder.record(raw, "location.assign") })
	_ = location.Set("replace", func(raw string) { recorder.record(raw, "location.replace") })
	_ = location.Set("reload", func() {})
	_ = location.Set("toString", func() string { return current })
	return location
}

// applyURLFields sets raw's components (protocol, host, pathname, search,
// ...) as properties of obj, as location, URL and <a> elements have them.
func applyURLFields(obj *goja.Object, raw string) {
	u, err := url.Parse(raw)
	if err != nil {
		return
	}
	search, hash := "", ""
	if u.RawQuery != "" {
		search = "?" + u.RawQuery
	}
	if u.Fragment != "" {
		hash = "#" + u.Fragment
	}
	_ = obj.Set("protocol", protocolOf(u))
	_ = obj.Set("host", u.Host)
	_ = obj.Set("hostname", u.Hostname())
	_ = obj.Set("port", u.Port())
	_ = obj.Set("pathname", defaultPath(u.Path))
	_ = obj.Set("search", search)
	_ = obj.Set("hash", hash)
	_ = obj.Set("origin", originOf(u))
}

// installURLConstructor defines URL: new URL(url, base) resolves url against
// base, or against defaultBase (the page URL) when base is absent.
// searchParams is the URLSearchParams constructor (see
// installURLSearchParams).
func installURLConstructor(runtime *goja.Runtime, defaultBase string, searchParams *goja.Object) {
	_ = runtime.Set("URL", func(call goja.ConstructorCall) *goja.Object {
		raw := ""
		if len(call.Arguments) > 0 {
			raw = call.Argument(0).String()
		}
		base := defaultBase
		if len(call.Arguments) > 1 && !goja.IsUndefined(call.Argument(1)) && !goja.IsNull(call.Argument(1)) {
			baseValue := call.Argument(1)
			if obj, ok := baseValue.(*goja.Object); ok {
				if href := obj.Get("href"); href != nil && !goja.IsUndefined(href) {
					base = href.String()
				} else {
					base = baseValue.String()
				}
			} else {
				base = baseValue.String()
			}
		}
		resolved := resolveAgainst(base, raw)
		obj := call.This
		_ = obj.Set("href", resolved)
		applyURLFields(obj, resolved)
		// searchParams is a snapshot, not a live view: mutating it does not update
		// .search/.href. Enough for reading query parameters.
		search := ""
		if value := obj.Get("search"); value != nil {
			search = value.String()
		}
		_ = obj.Set("searchParams", newURLSearchParams(runtime, searchParams, search))
		_ = obj.Set("toString", func() string { return resolved })
		_ = obj.Set("toJSON", func() string { return resolved })
		return obj
	})
}

// resolveAgainst resolves raw against baseURL. Unlike resolveURL it keeps the
// fragment and any scheme, and returns raw unchanged if raw does not parse.
func resolveAgainst(baseURL, raw string) string {
	base, baseErr := url.Parse(baseURL)
	u, err := url.Parse(raw)
	if err != nil {
		return raw
	}
	if baseErr == nil {
		u = base.ResolveReference(u)
	}
	return u.String()
}

func protocolOf(u *url.URL) string {
	if u.Scheme == "" {
		return ""
	}
	return u.Scheme + ":"
}

func originOf(u *url.URL) string {
	if u.Scheme == "" || u.Host == "" {
		return ""
	}
	return u.Scheme + "://" + u.Host
}

func defaultPath(path string) string {
	if path == "" {
		return "/"
	}
	return path
}

// newStorageStub is an in-memory Storage (localStorage, sessionStorage) that
// starts empty in every session. key(i) orders keys by name.
func newStorageStub(runtime *goja.Runtime) *goja.Object {
	data := make(map[string]string)
	storage := runtime.NewObject()
	_ = storage.Set("getItem", func(key string) goja.Value {
		if value, ok := data[key]; ok {
			return runtime.ToValue(value)
		}
		return goja.Null()
	})
	_ = storage.Set("setItem", func(key, value string) { data[key] = value })
	_ = storage.Set("removeItem", func(key string) { delete(data, key) })
	_ = storage.Set("clear", func() {
		for key := range data {
			delete(data, key)
		}
	})
	_ = storage.Set("key", func(index int) goja.Value {
		keys := make([]string, 0, len(data))
		for key := range data {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		if index < 0 || index >= len(keys) {
			return goja.Null()
		}
		return runtime.ToValue(keys[index])
	})
	_ = storage.DefineAccessorProperty(
		"length",
		runtime.ToValue(func(goja.FunctionCall) goja.Value { return runtime.ToValue(len(data)) }),
		nil,
		goja.FLAG_TRUE,
		goja.FLAG_TRUE,
	)
	return storage
}

// installEventConstructors defines Event and CustomEvent, which share one
// constructor taking a type and the bubbles, cancelable, composed and detail
// options.
func installEventConstructors(runtime *goja.Runtime) {
	constructor := func(call goja.ConstructorCall) *goja.Object {
		obj := call.This
		eventType := ""
		if len(call.Arguments) > 0 {
			eventType = call.Argument(0).String()
		}
		_ = obj.Set("type", eventType)
		_ = obj.Set("bubbles", false)
		_ = obj.Set("cancelable", false)
		_ = obj.Set("composed", false)
		_ = obj.Set("defaultPrevented", false)
		_ = obj.Set("preventDefault", func() { _ = obj.Set("defaultPrevented", true) })
		_ = obj.Set("stopPropagation", func() {})
		_ = obj.Set("stopImmediatePropagation", func() {})
		if len(call.Arguments) > 1 && !goja.IsUndefined(call.Argument(1)) && !goja.IsNull(call.Argument(1)) {
			init := call.Argument(1).ToObject(runtime)
			_ = obj.Set("detail", init.Get("detail"))
			for _, property := range []string{"bubbles", "cancelable", "composed"} {
				if value := init.Get(property); value != nil && !goja.IsUndefined(value) {
					_ = obj.Set(property, value)
				}
			}
		}
		return obj
	}
	_ = runtime.Set("Event", constructor)
	_ = runtime.Set("CustomEvent", constructor)
}

// installSchedulingStubs defines timers and animation frames as tasks for
// the drain. Delays are not waited out: a timer runs in the current or next
// drain, or in the final one if its delay is lateTimerMs or more, and an
// interval runs only once.
func installSchedulingStubs(runtime *goja.Runtime, window *goja.Object, state *browserStubState) {
	setTimeout := func(call goja.FunctionCall) goja.Value {
		fn, ok := goja.AssertFunction(call.Argument(0))
		if !ok {
			return runtime.ToValue(0)
		}
		state.signals.note(SignalDeferredWork)
		// Extra arguments are forwarded to the callback; setTimeout(fn) and
		// setTimeout(fn, ms) pass none.
		var args []goja.Value
		if len(call.Arguments) > 2 {
			args = append(args, call.Arguments[2:]...)
		}
		delay := call.Argument(1).ToFloat()
		id := state.queueTask(func() error {
			_, err := fn(window, args...)
			return err
		}, delay >= lateTimerMs)
		return runtime.ToValue(id)
	}
	clearTimer := func(call goja.FunctionCall) goja.Value {
		state.cancel(call.Argument(0).ToInteger())
		return goja.Undefined()
	}
	requestAnimationFrame := func(call goja.FunctionCall) goja.Value {
		fn, ok := goja.AssertFunction(call.Argument(0))
		if !ok {
			return runtime.ToValue(0)
		}
		state.signals.note(SignalDeferredWork)
		id := state.queue(func() error {
			_, err := fn(window, runtime.ToValue(float64(0)))
			return err
		})
		return runtime.ToValue(id)
	}
	_ = runtime.Set("setTimeout", setTimeout)
	_ = runtime.Set("clearTimeout", clearTimer)
	_ = runtime.Set("setInterval", setTimeout) // Runs once during the bounded drain.
	_ = runtime.Set("clearInterval", clearTimer)
	_ = runtime.Set("requestAnimationFrame", requestAnimationFrame)
	_ = runtime.Set("cancelAnimationFrame", clearTimer)
	_ = window.Set("setTimeout", setTimeout)
	_ = window.Set("clearTimeout", runtime.Get("clearTimeout"))
	_ = window.Set("setInterval", setTimeout)
	_ = window.Set("clearInterval", runtime.Get("clearInterval"))
	_ = window.Set("requestAnimationFrame", requestAnimationFrame)
	_ = window.Set("cancelAnimationFrame", runtime.Get("cancelAnimationFrame"))
}

// installDocumentCookie gives document a cookie accessor over an in-memory
// jar. A write is parsed as a Set-Cookie header, and an expired cookie
// deletes its name; attributes such as path and domain are ignored. A read
// lists name=value pairs in the order the names were first set.
func installDocumentCookie(runtime *goja.Runtime, document *goja.Object) {
	var names []string
	values := map[string]string{}
	_ = document.DefineAccessorProperty("cookie",
		runtime.ToValue(func(goja.FunctionCall) goja.Value {
			pairs := make([]string, 0, len(names))
			for _, name := range names {
				pairs = append(pairs, name+"="+values[name])
			}
			return runtime.ToValue(strings.Join(pairs, "; "))
		}),
		runtime.ToValue(func(call goja.FunctionCall) goja.Value {
			cookie, err := http.ParseSetCookie(call.Argument(0).String())
			if err != nil {
				return goja.Undefined()
			}
			expired := cookie.MaxAge < 0 || (!cookie.Expires.IsZero() && cookie.Expires.Before(time.Now()))
			_, present := values[cookie.Name]
			switch {
			case expired && present:
				delete(values, cookie.Name)
				for i, name := range names {
					if name == cookie.Name {
						names = append(names[:i], names[i+1:]...)
						break
					}
				}
			case !expired:
				if !present {
					names = append(names, cookie.Name)
				}
				values[cookie.Name] = cookie.Value
			}
			return goja.Undefined()
		}),
		goja.FLAG_FALSE, goja.FLAG_TRUE)
}

// installLegacyDateMethods adds the Annex B Date methods goja omits:
// toGMTString (common in cookie-writing code), getYear and setYear.
func installLegacyDateMethods(runtime *goja.Runtime) {
	_, _ = runtime.RunString(`(function () {
		var p = Date.prototype;
		function define(name, fn) {
			if (!(name in p)) Object.defineProperty(p, name, {value: fn, writable: true, configurable: true});
		}
		define("toGMTString", p.toUTCString);
		define("getYear", function () { return this.getFullYear() - 1900; });
		define("setYear", function (year) {
			year = Number(year);
			return this.setFullYear(year >= 0 && year <= 99 ? year + 1900 : year);
		});
	})()`)
}

// installBase64Stubs defines btoa and atob over Latin-1 "binary strings".
// Input they cannot convert throws an error named InvalidCharacterError, as
// in Chrome.
func installBase64Stubs(runtime *goja.Runtime, window *goja.Object) {
	invalid := func(msg string) {
		e := runtime.NewTypeError(msg)
		_ = e.Set("name", "InvalidCharacterError")
		panic(e)
	}

	btoa := func(call goja.FunctionCall) goja.Value {
		s := call.Argument(0).String()
		buf := make([]byte, 0, len(s))
		for _, r := range s {
			if r > 0xFF {
				invalid("btoa: the string contains characters outside of the Latin1 range")
			}
			buf = append(buf, byte(r))
		}
		return runtime.ToValue(base64.StdEncoding.EncodeToString(buf))
	}

	atob := func(call goja.FunctionCall) goja.Value {
		// forgiving-base64 decode: drop ASCII whitespace, then at most two
		// trailing "=" when the length is a multiple of four.
		s := strings.Map(func(r rune) rune {
			switch r {
			case ' ', '\t', '\n', '\f', '\r':
				return -1
			}
			return r
		}, call.Argument(0).String())
		if len(s)%4 == 0 {
			s = strings.TrimSuffix(strings.TrimSuffix(s, "="), "=")
		}
		if len(s)%4 == 1 {
			invalid("atob: the string to be decoded is not correctly encoded")
		}
		decoded, err := base64.RawStdEncoding.DecodeString(s)
		if err != nil {
			invalid("atob: the string to be decoded is not correctly encoded")
		}
		// A "binary string": one UTF-16 unit per byte.
		units := make([]rune, len(decoded))
		for i, b := range decoded {
			units[i] = rune(b)
		}
		return runtime.ToValue(string(units))
	}

	_ = runtime.Set("btoa", btoa)
	_ = runtime.Set("atob", atob)
	_ = window.Set("btoa", runtime.Get("btoa"))
	_ = window.Set("atob", runtime.Get("atob"))
}

// installMatchMedia defines matchMedia. No query matches, and the change
// listeners a result accepts never fire.
func installMatchMedia(runtime *goja.Runtime, window *goja.Object, state *browserStubState) {
	matchMedia := func(query string) *goja.Object {
		result := runtime.NewObject()
		_ = result.Set("matches", false)
		_ = result.Set("media", query)
		_ = result.Set("onchange", goja.Null())
		state.addEventTarget(result)
		_ = result.Set("addListener", result.Get("addEventListener"))
		_ = result.Set("removeListener", result.Get("removeEventListener"))
		return result
	}
	_ = runtime.Set("matchMedia", matchMedia)
	_ = window.Set("matchMedia", matchMedia)
}

func resolvedPromise(runtime *goja.Runtime, value interface{}) goja.Value {
	promise, resolve, _ := runtime.NewPromise()
	_ = resolve(value)
	return runtime.ToValue(promise)
}

// newStyleSheetStub is a CSSStyleSheet, constructed or a <style>'s sheet,
// whose rules are kept as CSS (see ScriptMarkup). CSS-in-JS libraries add
// their rules this way in production rather than as a <style>'s text.
func newStyleSheetStub(runtime *goja.Runtime, recorder *urlRecorder) *goja.Object {
	sheet := runtime.NewObject()
	_ = sheet.Set("cssRules", runtime.NewArray())
	_ = sheet.Set("insertRule", func(rule string, index ...int) int {
		recorder.recordMarkup(MarkupCSS, "insertRule", rule)
		if len(index) > 0 {
			return index[0]
		}
		return 0
	})
	_ = sheet.Set("deleteRule", func(int) {})
	_ = sheet.Set("replaceSync", func(text string) {
		recorder.recordMarkup(MarkupCSS, "replaceSync", text)
	})
	_ = sheet.Set("replace", func(text string) goja.Value {
		recorder.recordMarkup(MarkupCSS, "replace", text)
		return resolvedPromise(runtime, sheet)
	})
	return sheet
}

// newResponseStub is the fetch Response for a request not fetched for real:
// a 200 with an empty body.
func newResponseStub(runtime *goja.Runtime) *goja.Object {
	response := runtime.NewObject()
	_ = response.Set("ok", true)
	_ = response.Set("status", 200)
	_ = response.Set("statusText", "OK")
	_ = response.Set("url", "")
	_ = response.Set("redirected", false)
	_ = response.Set("type", "basic")
	_ = response.Set("headers", runtime.NewObject())
	_ = response.Set("body", goja.Null())
	_ = response.Set("bodyUsed", false)
	_ = response.Set("text", func() goja.Value { return resolvedPromise(runtime, "") })
	_ = response.Set("json", func() goja.Value { return resolvedPromise(runtime, runtime.NewObject()) })
	_ = response.Set("blob", func() goja.Value { return resolvedPromise(runtime, runtime.NewObject()) })
	_ = response.Set("arrayBuffer", func() goja.Value {
		return resolvedPromise(runtime, runtime.NewArrayBuffer(nil))
	})
	_ = response.Set("clone", func() *goja.Object { return response })
	return response
}

// newRealResponseStub builds a fetch Response backed by a real fetched body
// (see Options.FetchResource), so scripts that branch on response.json() or
// .text() see real data.
func newRealResponseStub(runtime *goja.Runtime, result RealFetchResult) *goja.Object {
	response := runtime.NewObject()
	body := result.Body
	text := string(body)
	_ = response.Set("ok", result.StatusCode >= 200 && result.StatusCode < 300)
	_ = response.Set("status", result.StatusCode)
	_ = response.Set("statusText", http.StatusText(result.StatusCode))
	_ = response.Set("url", "")
	_ = response.Set("redirected", false)
	_ = response.Set("type", "basic")
	_ = response.Set("headers", runtime.NewObject())
	_ = response.Set("body", goja.Null())
	_ = response.Set("bodyUsed", false)
	_ = response.Set("text", func() goja.Value { return resolvedPromise(runtime, text) })
	_ = response.Set("json", func() goja.Value {
		var parsed interface{}
		if err := json.Unmarshal(body, &parsed); err != nil {
			promise, _, reject := runtime.NewPromise()
			_ = reject(runtime.NewGoError(err))
			return runtime.ToValue(promise)
		}
		return resolvedPromise(runtime, parsed)
	})
	_ = response.Set("blob", func() goja.Value { return resolvedPromise(runtime, runtime.NewObject()) })
	_ = response.Set("arrayBuffer", func() goja.Value {
		return resolvedPromise(runtime, runtime.NewArrayBuffer(body))
	})
	_ = response.Set("clone", func() *goja.Object { return response })
	return response
}

// installFetchStubs defines fetch, Headers, Request and Response. fetch
// records its URL. A GET is fetched for real through fetchResource when that
// is set and succeeds; anything else resolves to newResponseStub's empty 200.
func installFetchStubs(runtime *goja.Runtime, recorder *urlRecorder, fetchResource func(rawURL string, headers map[string]string) (RealFetchResult, bool)) {
	// headerValues holds each Headers object's entries, and requestHeaders
	// each Request's, so fetch() can send what the script set.
	headerValues := map[*goja.Object]map[string]string{}
	requestHeaders := map[*goja.Object]map[string]string{}

	_ = runtime.Set("Headers", func(call goja.ConstructorCall) *goja.Object {
		headers := call.This
		values := headersFromInit(runtime, call.Argument(0), headerValues)
		headerValues[headers] = values
		_ = headers.Set("append", func(k, v string) { values[strings.ToLower(k)] = v })
		_ = headers.Set("set", func(k, v string) { values[strings.ToLower(k)] = v })
		_ = headers.Set("get", func(k string) goja.Value {
			if v, ok := values[strings.ToLower(k)]; ok {
				return runtime.ToValue(v)
			}
			return goja.Null()
		})
		_ = headers.Set("has", func(k string) bool { _, ok := values[strings.ToLower(k)]; return ok })
		_ = headers.Set("delete", func(k string) { delete(values, strings.ToLower(k)) })
		return headers
	})

	_ = runtime.Set("Request", func(call goja.ConstructorCall) *goja.Object {
		request := call.This
		raw := ""
		if len(call.Arguments) > 0 {
			raw = call.Argument(0).String()
		}
		values := map[string]string{}
		if source, ok := call.Argument(0).(*goja.Object); ok {
			if value := source.Get("url"); value != nil && !goja.IsUndefined(value) {
				raw = value.String()
			}
			for k, v := range requestHeaders[source] {
				values[k] = v
			}
		}
		if init, ok := call.Argument(1).(*goja.Object); ok {
			for k, v := range headersFromInit(runtime, init.Get("headers"), headerValues) {
				values[k] = v
			}
		}
		requestHeaders[request] = values
		_ = request.Set("url", resolveAgainst(recorder.pageURL, raw))
		_ = request.Set("method", "GET")
		_ = request.Set("headers", runtime.NewObject())
		_ = request.Set("clone", func() *goja.Object { return request })
		return request
	})

	_ = runtime.Set("Response", func(call goja.ConstructorCall) *goja.Object {
		return newResponseStub(runtime)
	})

	fetch := func(call goja.FunctionCall) goja.Value {
		raw := ""
		method := "GET"
		headers := map[string]string{}
		if len(call.Arguments) > 0 {
			raw = call.Argument(0).String()
			if request, ok := call.Argument(0).(*goja.Object); ok {
				if value := request.Get("url"); value != nil && !goja.IsUndefined(value) {
					raw = value.String()
				}
				if value := request.Get("method"); value != nil && !goja.IsUndefined(value) {
					method = strings.ToUpper(value.String())
				}
				for k, v := range requestHeaders[request] {
					headers[k] = v
				}
			}
			recorder.record(raw, "fetch")
		}
		if init, ok := call.Argument(1).(*goja.Object); ok {
			if value := init.Get("method"); value != nil && !goja.IsUndefined(value) {
				method = strings.ToUpper(value.String())
			}
			for k, v := range headersFromInit(runtime, init.Get("headers"), headerValues) {
				headers[k] = v
			}
		}

		resolvedURL := resolveAgainst(recorder.pageURL, raw)

		// Only GET is real-fetched, to avoid side effects on the live site.
		if fetchResource != nil && method == "GET" {
			if result, ok := fetchResource(resolvedURL, headers); ok {
				response := newRealResponseStub(runtime, result)
				_ = response.Set("url", resolvedURL)
				return resolvedPromise(runtime, response)
			}
		}

		response := newResponseStub(runtime)
		_ = response.Set("url", resolvedURL)
		return resolvedPromise(runtime, response)
	}
	_ = runtime.Set("fetch", fetch)
	_ = runtime.GlobalObject().Set("fetch", fetch)
}

// headersFromInit reads a fetch() headers init: a Headers object (whose
// entries headerValues holds), an array of [name, value] pairs, or a plain
// object. Names are lowercased.
func headersFromInit(runtime *goja.Runtime, init goja.Value, headerValues map[*goja.Object]map[string]string) map[string]string {
	values := map[string]string{}
	object, ok := init.(*goja.Object)
	if !ok || init == nil || goja.IsUndefined(init) || goja.IsNull(init) {
		return values
	}
	if known, ok := headerValues[object]; ok {
		for k, v := range known {
			values[k] = v
		}
		return values
	}
	if exported, ok := object.Export().([]interface{}); ok {
		for _, item := range exported {
			if pair, ok := item.([]interface{}); ok && len(pair) == 2 {
				values[strings.ToLower(fmt.Sprint(pair[0]))] = fmt.Sprint(pair[1])
			}
		}
		return values
	}
	for _, key := range object.Keys() {
		if value := object.Get(key); value != nil && !goja.IsUndefined(value) {
			values[strings.ToLower(key)] = value.String()
		}
	}
	return values
}

// installXHRStub defines XMLHttpRequest. open records the URL. send
// completes in the drain, with the real response for a GET that
// fetchResource answers and an empty 200 otherwise, then calls
// onreadystatechange, onload and the load listeners once.
func installXHRStub(
	runtime *goja.Runtime,
	recorder *urlRecorder,
	state *browserStubState,
	fetchResource func(rawURL string, headers map[string]string) (RealFetchResult, bool),
) {
	_ = runtime.Set("XMLHttpRequest", func(goja.ConstructorCall) *goja.Object {
		xhr := runtime.NewObject()
		_ = xhr.Set("readyState", 0)
		_ = xhr.Set("status", 0)
		_ = xhr.Set("responseText", "")
		_ = xhr.Set("response", "")
		_ = xhr.Set("onreadystatechange", goja.Null())
		_ = xhr.Set("onload", goja.Null())
		state.addEventTarget(xhr)

		var openMethod, openURL string
		requestHeaders := map[string]string{}
		_ = xhr.Set("open", func(method, rawURL string) {
			openMethod = strings.ToUpper(method)
			openURL = resolveAgainst(recorder.pageURL, rawURL)
			recorder.record(rawURL, "xhr")
			_ = xhr.Set("readyState", 1)
		})
		// The headers go with the real fetch: servers can answer differently
		// (OneTrust's geolocation API sends JSONP without Accept: application/json).
		_ = xhr.Set("setRequestHeader", func(name, value string) {
			requestHeaders[strings.ToLower(name)] = value
		})
		_ = xhr.Set("send", func() {
			state.queue(func() error {
				status := 200
				responseText := ""
				// Only GET is real-fetched, as in installFetchStubs.
				if fetchResource != nil && openMethod == "GET" {
					if result, ok := fetchResource(openURL, requestHeaders); ok {
						status = result.StatusCode
						responseText = string(result.Body)
					}
				}
				_ = xhr.Set("readyState", 4)
				_ = xhr.Set("status", status)
				_ = xhr.Set("responseText", responseText)
				_ = xhr.Set("response", responseText)
				var first error
				for _, property := range []string{"onreadystatechange", "onload"} {
					if fn, ok := goja.AssertFunction(xhr.Get(property)); ok {
						if _, err := fn(xhr, state.event(strings.TrimPrefix(property, "on"), xhr)); err != nil && first == nil {
							first = err
						}
					}
				}
				for _, err := range state.dispatch(xhr, "load", state.event("load", xhr)) {
					if first == nil {
						first = err
					}
				}
				return first
			})
		})
		_ = xhr.Set("abort", func() {})
		return xhr
	})
}

// newElementStub builds one element. initialText and initialAttrs seed
// textContent and the attributes without their setters, since the engine
// creating a node is not a script writing to it.
func newElementStub(
	runtime *goja.Runtime,
	tag string,
	recorder *urlRecorder,
	state *browserStubState,
	wrapPermissive func(*goja.Object, string) *goja.Object,
	initialText string,
	initialAttrs map[string]string,
) *goja.Object {
	el := runtime.NewObject()
	// elProxy is the wrapped element this function returns. Closures that hand
	// the element to other objects use it rather than el, so scripts always see
	// one identity; it is set before any of them can run.
	var elProxy *goja.Object
	attrs := make(map[string]string)
	if strings.EqualFold(tag, "script") {
		state.scriptAttrs[el] = attrs
	}
	kids := &childList{state: state}
	tag = strings.ToLower(tag)
	if proto := state.prototypeFor(tag); proto != nil {
		_ = el.SetPrototype(proto)
	}

	// Text, comment and fragment nodes are made here too; they carry the
	// nodeType and nodeName Chrome gives them, and no tagName.
	switch tag {
	case "#text", "#comment", "#document-fragment":
		_ = el.Set("nodeName", tag)
		_ = el.Set("nodeType", map[string]int{"#text": 3, "#comment": 8, "#document-fragment": 11}[tag])
	default:
		_ = el.Set("tagName", strings.ToUpper(tag))
		_ = el.Set("nodeName", strings.ToUpper(tag))
		_ = el.Set("nodeType", 1)
	}
	_ = el.Set("id", "")
	_ = el.Set("value", "")
	_ = el.Set("parentNode", goja.Null())
	_ = el.Set("previousSibling", goja.Null())
	_ = el.Set("nextSibling", goja.Null())
	_ = el.Set("children", runtime.NewArray())
	_ = el.Set("childNodes", runtime.NewArray())
	// What a browser reports for an element with no layout. As phantoms,
	// offsetParent would always be truthy and `while (el) { ...; el =
	// el.offsetParent }` position loops would never end.
	_ = el.Set("offsetParent", goja.Null())
	for _, dim := range []string{"scrollTop", "scrollLeft", "scrollWidth", "scrollHeight", "clientWidth", "clientHeight", "offsetWidth", "offsetHeight", "offsetTop", "offsetLeft"} {
		_ = el.Set(dim, 0)
	}
	// parentElement follows parentNode (which appendChild maintains), for the
	// same reason: upward walks test it for truthiness. It is the parent
	// only when that is an element, as in a browser.
	_ = el.DefineAccessorProperty(
		"parentElement",
		runtime.ToValue(func(goja.FunctionCall) goja.Value {
			if parent, ok := el.Get("parentNode").(*goja.Object); ok {
				if nodeType := parent.Get("nodeType"); nodeType != nil && nodeType.ToInteger() == 1 {
					return parent
				}
			}
			return goja.Null()
		}),
		nil,
		goja.FLAG_FALSE,
		goja.FLAG_TRUE,
	)

	style := runtime.NewObject()
	_ = style.Set("setProperty", func(name, value string) {
		recorder.signals.note(SignalDOMStyle)
		recorder.recordMarkup(MarkupCSS, "style", value)
		_ = style.Set(name, value)
	})
	_ = style.Set("removeProperty", func(name string) { _ = style.Delete(name) })
	_ = style.Set("getPropertyValue", func(name string) string {
		if value := style.Get(name); value != nil && !goja.IsUndefined(value) {
			return value.String()
		}
		return ""
	})
	// Wrapped, so `el.style.<prop> = v` from a script is observable; the Go
	// closures above hold the raw object and bypass the trap by design.
	_ = el.Set("style", state.wrapStyleWrites(style))

	// className is the class attribute, and classList a DOMTokenList over it
	// (see domBehaviourProgram), created on first use. className is an accessor
	// so script writes are observable; internal writers set the backing string
	// directly so a setAttribute does not note a second dom-style signal.
	className := ""
	setClassName := func(value string) {
		className = value
		attrs["class"] = value
	}
	var classList *goja.Object
	_ = el.DefineAccessorProperty(
		"classList",
		runtime.ToValue(func(goja.FunctionCall) goja.Value {
			if classList != nil {
				return classList
			}
			classList = runtime.NewObject()
			if state.dom.tokenList != nil {
				list, err := state.dom.tokenList(goja.Undefined(),
					runtime.ToValue(func() string { return className }),
					runtime.ToValue(func(value string) {
						recorder.signals.note(SignalDOMStyle)
						setClassName(value)
					}))
				if obj, ok := list.(*goja.Object); err == nil && ok {
					classList = obj
				}
			}
			return classList
		}),
		// el.classList = "a b" sets the class, as Chrome's [PutForwards=value].
		runtime.ToValue(func(call goja.FunctionCall) goja.Value {
			recorder.signals.note(SignalDOMStyle)
			setClassName(call.Argument(0).String())
			return goja.Undefined()
		}),
		goja.FLAG_TRUE,
		goja.FLAG_TRUE,
	)

	_ = el.DefineAccessorProperty(
		"className",
		runtime.ToValue(func(goja.FunctionCall) goja.Value {
			return runtime.ToValue(className)
		}),
		runtime.ToValue(func(call goja.FunctionCall) goja.Value {
			if len(call.Arguments) > 0 {
				setClassName(call.Argument(0).String())
				recorder.signals.note(SignalDOMStyle)
			}
			return goja.Undefined()
		}),
		goja.FLAG_TRUE,
		goja.FLAG_TRUE,
	)

	// dataset mirrors the data-* attributes, as a browser's does:
	// data-cb-ignore-dynamic-children is dataset.cbIgnoreDynamicChildren.
	dataset := runtime.NewObject()
	_ = el.Set("dataset", dataset)
	datasetKey := func(name string) (string, bool) {
		rest, ok := strings.CutPrefix(name, "data-")
		if !ok {
			return "", false
		}
		parts := strings.Split(rest, "-")
		for i := 1; i < len(parts); i++ {
			if parts[i] != "" {
				parts[i] = strings.ToUpper(parts[i][:1]) + parts[i][1:]
			}
		}
		return strings.Join(parts, ""), true
	}

	setAttribute := func(name, value string) {
		name = strings.ToLower(name)
		attrs[name] = value
		if key, ok := datasetKey(name); ok {
			_ = dataset.Set(key, value)
		}
		switch name {
		case "class", "style":
			recorder.signals.note(SignalDOMStyle)
			if name == "class" {
				className = value
			} else {
				recorder.recordMarkup(MarkupCSS, "style", value)
			}
		case "id":
			_ = el.Set("id", value)
		case "src", "href":
			// record() notes the URL-discovery signal for these, so noting
			// an attribute signal too would count the same act twice.
			recorder.record(value, "element."+tag+"."+name)
			if tag == "script" && name == "src" {
				state.noteScriptElement(resolveURL(recorder.pageURL, value), el)
			}
		default:
			recorder.signals.note(SignalDOMAttr)
		}
	}
	_ = el.Set("getAttribute", func(name string) goja.Value {
		if value, ok := attrs[strings.ToLower(name)]; ok {
			return runtime.ToValue(value)
		}
		return goja.Null()
	})
	_ = el.Set("setAttribute", setAttribute)
	_ = el.Set("hasAttribute", func(name string) bool { _, ok := attrs[strings.ToLower(name)]; return ok })
	_ = el.Set("removeAttribute", func(name string) {
		name = strings.ToLower(name)
		delete(attrs, name)
		if key, ok := datasetKey(name); ok {
			_ = dataset.Delete(key)
		}
		if name == "class" {
			className = ""
		}
	})
	_ = el.Set("getAttributeNames", func() *goja.Object {
		sorted := make([]string, 0, len(attrs))
		for name := range attrs {
			sorted = append(sorted, name)
		}
		sort.Strings(sorted)
		names := make([]interface{}, len(sorted))
		for i, name := range sorted {
			names[i] = name
		}
		return runtime.NewArray(names...)
	})
	for name, value := range initialAttrs {
		name = strings.ToLower(name)
		attrs[name] = value
		if key, ok := datasetKey(name); ok {
			_ = dataset.Set(key, value)
		}
		switch name {
		case "id":
			_ = el.Set("id", value)
		case "class":
			className = value
		case "src":
			if tag == "script" {
				state.noteScriptElement(resolveURL(recorder.pageURL, value), el)
			}
		}
	}
	_ = el.Set("toggleAttribute", func(name string, force ...bool) bool {
		key := strings.ToLower(name)
		_, exists := attrs[key]
		value := !exists
		if len(force) > 0 {
			value = force[0]
		}
		if value {
			attrs[key] = ""
		} else {
			delete(attrs, key)
		}
		return value
	})

	// textContent and innerHTML are accessors rather than plain values so a
	// script's write to them is observable.
	textContent := initialText
	innerHTML := ""
	// Writing either replaces the element's children, as in a browser. The
	// one child put in their place stands for what the text or markup would
	// parse into: a text node, or an element of the markup's first tag.
	replaceChildren := func(value string, markup bool) {
		kids.clear()
		if value == "" || tag == "#text" || tag == "#comment" {
			return
		}
		childTag, childText := "#text", value
		if markup {
			if m := leadingMarkupTag.FindStringSubmatch(value); m != nil {
				childTag, childText = strings.ToLower(m[1]), ""
			} else if strings.HasPrefix(strings.TrimSpace(value), "<!--") {
				childTag = "#comment"
			}
		}
		child := newElementStub(runtime, childTag, recorder, state, wrapPermissive, childText, nil)
		_ = child.Set("ownerDocument", el.Get("ownerDocument"))
		kids.add(child)
	}

	var textGetter, textSetter goja.Value
	for _, property := range []string{"textContent", "innerHTML"} {
		property := property
		backing := &textContent
		if property == "innerHTML" {
			backing = &innerHTML
		}

		getter := runtime.ToValue(func(goja.FunctionCall) goja.Value {
			return runtime.ToValue(*backing)
		})
		setter := runtime.ToValue(func(call goja.FunctionCall) goja.Value {
			if len(call.Arguments) > 0 {
				*backing = call.Argument(0).String()
				replaceChildren(*backing, property == "innerHTML")
				recorder.signals.note(SignalDOMText)
				if property == "innerHTML" {
					recorder.signals.note(SignalDOMInsert)
				}
				switch {
				case tag == "style":
					recorder.recordMarkup(MarkupCSS, "style."+property, *backing)
				case property == "innerHTML" && tag != "script":
					recorder.recordMarkup(MarkupHTML, "innerHTML", *backing)
				}
			}
			return goja.Undefined()
		})
		_ = el.DefineAccessorProperty(property, getter, setter, goja.FLAG_TRUE, goja.FLAG_TRUE)
		if property == "textContent" {
			textGetter, textSetter = getter, setter
		}
	}
	// A text or comment node's text is its data and nodeValue as well.
	if tag == "#text" || tag == "#comment" {
		for _, alias := range []string{"data", "nodeValue"} {
			_ = el.DefineAccessorProperty(alias, textGetter, textSetter, goja.FLAG_TRUE, goja.FLAG_TRUE)
		}
	}

	// outerHTML reads back as the element around its innerHTML, and writing
	// it, like insertAdjacentHTML, is markup an innerHTML write would be.
	_ = el.DefineAccessorProperty(
		"outerHTML",
		runtime.ToValue(func(goja.FunctionCall) goja.Value {
			return runtime.ToValue("<" + tag + ">" + innerHTML + "</" + tag + ">")
		}),
		runtime.ToValue(func(call goja.FunctionCall) goja.Value {
			if len(call.Arguments) > 0 {
				recorder.signals.note(SignalDOMInsert)
				recorder.recordMarkup(MarkupHTML, "outerHTML", call.Argument(0).String())
			}
			return goja.Undefined()
		}),
		goja.FLAG_TRUE,
		goja.FLAG_TRUE,
	)
	_ = el.Set("insertAdjacentHTML", func(position, markup string) {
		recorder.signals.note(SignalDOMInsert)
		recorder.recordMarkup(MarkupHTML, "insertAdjacentHTML", markup)
	})
	if tag == "style" {
		_ = el.Set("sheet", newStyleSheetStub(runtime, recorder))
	}

	// src and href are their attributes: a write records the URL through
	// setAttribute, and a read returns it as written rather than resolved. An
	// <a> also takes the URL's parts (host, pathname, ...), as in a browser.
	for _, property := range []string{"src", "href"} {
		property := property
		_ = el.DefineAccessorProperty(
			property,
			runtime.ToValue(func(goja.FunctionCall) goja.Value {
				return runtime.ToValue(attrs[property])
			}),
			runtime.ToValue(func(call goja.FunctionCall) goja.Value {
				if len(call.Arguments) > 0 {
					setAttribute(property, call.Argument(0).String())
					if tag == "a" && property == "href" {
						applyURLFields(el, resolveAgainst(recorder.pageURL, call.Argument(0).String()))
					}
				}
				return goja.Undefined()
			}),
			goja.FLAG_TRUE,
			goja.FLAG_TRUE,
		)
	}

	kids.sync = func() {
		items := make([]interface{}, len(kids.nodes))
		for i, child := range kids.nodes {
			items[i] = child
		}
		array := runtime.NewArray(items...)
		_ = el.Set("children", array)
		_ = el.Set("childNodes", array)
	}
	_ = el.DefineAccessorProperty("firstChild", runtime.ToValue(func(goja.FunctionCall) goja.Value {
		return kids.first()
	}), nil, goja.FLAG_TRUE, goja.FLAG_TRUE)
	_ = el.DefineAccessorProperty("lastChild", runtime.ToValue(func(goja.FunctionCall) goja.Value {
		return kids.last()
	}), nil, goja.FLAG_TRUE, goja.FLAG_TRUE)
	_ = el.Set("hasChildNodes", func() bool { return len(kids.nodes) > 0 })
	appendChild := func(child goja.Value) goja.Value {
		recorder.signals.note(SignalDOMInsert)
		if obj, ok := child.(*goja.Object); ok {
			if obj == elProxy {
				return child
			}
			kids.add(obj)

			// A src is normally discovered by the .src/setAttribute hook. This
			// catches a child that already had one (e.g. cloned); registerDynamicScripts
			// dedupes by URL.
			if tagValue := obj.Get("tagName"); tagValue != nil && !goja.IsUndefined(tagValue) &&
				strings.EqualFold(tagValue.String(), "script") {
				if srcValue := obj.Get("src"); srcValue != nil && !goja.IsUndefined(srcValue) && srcValue.String() != "" {
					recorder.record(srcValue.String(), "element.script.appendChild")
				}
			}
		}
		return child
	}
	_ = el.Set("appendChild", appendChild)
	// prepend and insertBefore append too, ignoring the position asked for.
	_ = el.Set("prepend", appendChild)
	_ = el.Set("insertBefore", func(child, _ goja.Value) goja.Value { return appendChild(child) })
	_ = el.Set("removeChild", func(child goja.Value) goja.Value {
		recorder.signals.note(SignalDOMRemove)
		if obj, ok := child.(*goja.Object); ok {
			kids.remove(obj)
			_ = obj.Set("parentNode", goja.Null())
			if state.onRemove != nil {
				state.onRemove(obj)
			}
		}
		return child
	})
	_ = el.Set("remove", func() {
		recorder.signals.note(SignalDOMRemove)
		if parent := state.parentList[elProxy]; parent != nil {
			parent.remove(elProxy)
		}
		_ = el.Set("parentNode", goja.Null())
		if state.onRemove != nil {
			state.onRemove(elProxy)
		}
	})
	_ = el.Set("contains", func(goja.Value) bool { return false })
	_ = el.Set("focus", func() {})
	_ = el.Set("blur", func() {})
	_ = el.Set("click", func() {})
	_ = el.Set("getBoundingClientRect", func() map[string]float64 {
		return map[string]float64{"x": 0, "y": 0, "top": 0, "left": 0, "right": 0, "bottom": 0, "width": 0, "height": 0}
	})
	_ = el.Set("getElementsByTagName", func(childTag string) *goja.Object {
		return runtime.NewArray(newElementStub(runtime, childTag, recorder, state, wrapPermissive, "", nil))
	})
	// querySelector answers as document.querySelector does (see there);
	// querySelectorAll finds nothing.
	_ = el.Set("querySelector", func(selector string) goja.Value {
		if state.querySelector != nil {
			return state.querySelector(selector)
		}
		return goja.Null()
	})
	_ = el.Set("querySelectorAll", func(string) *goja.Object { return state.nodeList() })
	state.addEventTarget(el)
	elProxy = wrapPermissive(el, chromeInterfaceFor(tag))
	kids.owner = elProxy
	state.childLists[elProxy] = kids
	if initialText != "" && tag != "#text" && tag != "#comment" {
		replaceChildren(initialText, false)
	}
	return elProxy
}

// extractQuotedHTTPURLs returns the absolute and protocol-relative URLs in
// markup, which it splits on quotes, angle brackets and whitespace.
func extractQuotedHTTPURLs(markup string) []string {
	var found []string
	for _, token := range strings.FieldsFunc(markup, func(r rune) bool {
		return r == '\'' || r == '"' || r == '<' || r == '>' || r == ' ' || r == '\n' || r == '\t'
	}) {
		if strings.HasPrefix(token, "http://") || strings.HasPrefix(token, "https://") || strings.HasPrefix(token, "//") {
			found = append(found, token)
		}
	}
	return found
}

// staticAssetPathPattern matches a quoted root-relative path with a common
// static-asset extension (e.g. "/_next/static/chunks/foo.js"); bundles
// rarely hardcode their own origin.
var staticAssetPathPattern = regexp.MustCompile(`["'` + "`" + `](/[^"'` + "`" + `\s]*?\.(?:m?js|cjs|css|json|woff2?|png|jpe?g|svg|webp|gif))["'` + "`" + `]`)

// extractStaticURLFallback scans a script's text for absolute URLs and
// root-relative asset paths (see scanScriptText for when).
func extractStaticURLFallback(source string) []string {
	found := completeQuotedHTTPURLs(source)
	for _, m := range staticAssetPathPattern.FindAllStringSubmatch(source, -1) {
		found = append(found, m[1])
	}
	return found
}

// completeQuotedHTTPURLs is extractQuotedHTTPURLs for script source. It skips
// URLs the script completes at run time: those ending in "=", "?" or "&",
// and those whose closing quote is followed by "+".
func completeQuotedHTTPURLs(source string) []string {
	separator := func(c byte) bool {
		return c == '\'' || c == '"' || c == '<' || c == '>' || c == ' ' || c == '\n' || c == '\t'
	}
	var found []string
	for i := 0; i < len(source); {
		for i < len(source) && separator(source[i]) {
			i++
		}
		start := i
		for i < len(source) && !separator(source[i]) {
			i++
		}
		token := source[start:i]
		if !strings.HasPrefix(token, "http://") && !strings.HasPrefix(token, "https://") && !strings.HasPrefix(token, "//") {
			continue
		}
		if strings.HasSuffix(token, "=") || strings.HasSuffix(token, "?") || strings.HasSuffix(token, "&") {
			continue
		}
		if i < len(source) && (source[i] == '"' || source[i] == '\'') {
			if rest := strings.TrimLeft(source[i+1:], " \t\r\n"); strings.HasPrefix(rest, "+") {
				continue
			}
		}
		found = append(found, token)
	}
	return found
}

// installJQueryStub defines a minimal jQuery and $, so code that calls
// jQuery does not throw where the real library has not run. $(fn) and
// .ready(fn) call fn at once; selection methods do nothing and return the
// selection, for chaining. A real jQuery the page loads replaces it.
func installJQueryStub(runtime *goja.Runtime, window *goja.Object) {
	var jquery func(goja.FunctionCall) goja.Value
	// Selections inherit from jQuery.fn, so a plugin's $.fn.foo is callable
	// on one: "Object has no member 'owlCarousel'" otherwise.
	fn := runtime.NewObject()
	jqObject := func() *goja.Object {
		obj := runtime.NewObject()
		_ = obj.SetPrototype(fn)
		_ = obj.Set("length", 1)
		_ = obj.Set("ready", func(call goja.FunctionCall) goja.Value {
			if fn, ok := goja.AssertFunction(call.Argument(0)); ok {
				_, _ = fn(goja.Undefined(), runtime.Get("jQuery"))
			}
			return obj
		})
		for _, method := range []string{
			"addClass", "removeClass", "toggleClass", "attr", "prop", "css", "on", "off",
			"each", "find", "first", "eq", "append", "prepend", "hide", "show", "remove",
			"text", "html", "val", "trigger", "is", "hasClass", "data", "removeData",
			"closest", "parent", "parents", "siblings", "children", "not", "filter",
			"one", "bind", "unbind", "delegate", "undelegate", "clone", "empty",
			"before", "after", "wrap", "unwrap", "detach", "toggle", "focus", "blur",
			"click", "submit", "change", "resize", "scroll", "animate", "stop",
			"slideUp", "slideDown", "fadeIn", "fadeOut", "offset", "position",
			"width", "height", "outerWidth", "outerHeight", "serialize", "map", "index",
			"scrollTop", "scrollLeft",
		} {
			_ = obj.Set(method, func(goja.FunctionCall) goja.Value { return obj })
		}
		return obj
	}
	jquery = func(call goja.FunctionCall) goja.Value {
		obj := jqObject()
		if fn, ok := goja.AssertFunction(call.Argument(0)); ok {
			_, _ = fn(goja.Undefined(), runtime.Get("jQuery"))
		}
		return obj
	}
	jq := runtime.ToValue(jquery).ToObject(runtime)
	_ = jq.Set("fn", fn)
	_ = jq.Set("noConflict", func() goja.Value { return runtime.Get("jQuery") })
	// Static $.ready and $.Deferred, distinct from the per-instance
	// $(document).ready.
	_ = jq.Set("ready", func(call goja.FunctionCall) goja.Value {
		if fn, ok := goja.AssertFunction(call.Argument(0)); ok {
			_, _ = fn(goja.Undefined(), runtime.Get("jQuery"))
		}
		return jq
	})
	_ = jq.Set("Deferred", newJQueryDeferred(runtime))
	if value, err := runtime.RunProgram(jqueryStaticsProgram); err == nil {
		if install, ok := goja.AssertFunction(value); ok {
			_, _ = install(goja.Undefined(), jq)
		}
	}
	_ = runtime.Set("jQuery", jq)
	_ = runtime.Set("$", jq)
	_ = window.Set("jQuery", jq)
	_ = window.Set("$", jq)
}

// jqueryStaticsProgram gives the stub jQuery the static functions pages call
// on it: $.each, $.extend, $.ajax and its shorthands, type tests and array
// helpers.
var jqueryStaticsProgram = goja.MustCompile("jquery-statics", `(function ($) {
	var hasOwn = Object.prototype.hasOwnProperty, slice = Array.prototype.slice;
	function noop() {}
	$.noop = noop;
	$.each = function (obj, fn) {
		if (obj == null) return obj;
		if (typeof obj.length === "number" && typeof obj !== "function") {
			for (var i = 0; i < obj.length; i++) {
				if (fn.call(obj[i], i, obj[i]) === false) break;
			}
		} else {
			for (var k in obj) {
				if (hasOwn.call(obj, k) && fn.call(obj[k], k, obj[k]) === false) break;
			}
		}
		return obj;
	};
	$.isFunction = function (x) { return typeof x === "function"; };
	$.isArray = Array.isArray;
	$.isPlainObject = function (x) {
		return x !== null && typeof x === "object" &&
			(Object.getPrototypeOf(x) === Object.prototype || Object.getPrototypeOf(x) === null);
	};
	$.isEmptyObject = function (x) { for (var k in x) return false; return true; };
	$.isNumeric = function (x) { return !isNaN(parseFloat(x)) && isFinite(x); };
	$.isWindow = function (x) { return x != null && x === x.window; };
	$.type = function (x) {
		if (x == null) return String(x);
		if (Array.isArray(x)) return "array";
		if (x instanceof Date) return "date";
		if (x instanceof RegExp) return "regexp";
		return typeof x;
	};
	$.extend = $.fn.extend = function () {
		var args = slice.call(arguments), deep = false;
		if (typeof args[0] === "boolean") deep = args.shift();
		var target = args.length > 1 ? args.shift() : this;
		if (target == null || (typeof target !== "object" && typeof target !== "function")) target = {};
		args.forEach(function (src) {
			if (src == null) return;
			for (var k in src) {
				var v = src[k];
				if (v === target || v === undefined) continue;
				if (deep && Array.isArray(v)) {
					target[k] = $.extend(true, Array.isArray(target[k]) ? target[k] : [], v);
				} else if (deep && $.isPlainObject(v)) {
					target[k] = $.extend(true, $.isPlainObject(target[k]) ? target[k] : {}, v);
				} else {
					target[k] = v;
				}
			}
		});
		return target;
	};
	$.inArray = function (v, arr, i) { return arr == null ? -1 : Array.prototype.indexOf.call(arr, v, i); };
	$.map = function (arr, fn) {
		var out = [];
		$.each(arr, function (i, v) { var r = fn(v, i); if (r != null) out = out.concat(r); });
		return out;
	};
	$.grep = function (arr, fn, invert) {
		return Array.prototype.filter.call(arr || [], function (v, i) { return !fn(v, i) !== !invert; });
	};
	$.merge = function (a, b) { Array.prototype.push.apply(a, slice.call(b)); return a; };
	$.makeArray = function (x) {
		return x == null ? [] : slice.call(typeof x.length === "number" && typeof x !== "string" ? x : [x]);
	};
	$.trim = function (s) { return s == null ? "" : String(s).trim(); };
	$.parseJSON = function (s) { return JSON.parse(s); };
	$.now = Date.now;
	$.proxy = function (fn, ctx) {
		if (typeof ctx === "string") { var owner = fn; fn = owner[ctx]; ctx = owner; }
		var extra = slice.call(arguments, 2);
		return function () { return fn.apply(ctx, extra.concat(slice.call(arguments))); };
	};
	$.param = function (o) {
		var parts = [];
		for (var k in o) {
			if (hasOwn.call(o, k)) parts.push(encodeURIComponent(k) + "=" + encodeURIComponent(o[k] == null ? "" : o[k]));
		}
		return parts.join("&");
	};
	$.support = {};
	$.browser = {};
	$.expr = {":": {}, pseudos: {}};
	$.fx = {};
	$.easing = {};
	$.cssHooks = {};
	$.event = {special: {}, add: noop, remove: noop, trigger: noop};
	$.Event = function (type, props) {
		return $.extend({type: type, preventDefault: noop, stopPropagation: noop,
			isDefaultPrevented: function () { return false; }}, props);
	};
	$.when = function () { var d = $.Deferred(); d.resolve.apply(d, arguments); return d.promise(); };
	$.ajaxSetup = $.ajaxPrefilter = $.ajaxTransport = noop;
	$.ajax = function (url, opts) {
		if (typeof url === "object") { opts = url; url = opts.url; }
		opts = opts || {};
		var d = $.Deferred();
		var method = String(opts.type || opts.method || "GET").toUpperCase();
		if (opts.dataType === "script") {
			var s = document.createElement("script");
			s.src = url;
			(document.head || document.documentElement).appendChild(s);
			d.resolve();
			return d;
		}
		var target = url;
		if (opts.data && method === "GET") {
			var q = typeof opts.data === "string" ? opts.data : $.param(opts.data);
			if (q) target = url + (url.indexOf("?") < 0 ? "?" : "&") + q;
		}
		fetch(target, {method: method}).then(function (r) {
			return (opts.dataType === "json" ? r.json() : r.text()).then(function (data) {
				if (typeof opts.success === "function") opts.success(data, "success", {});
				d.resolve(data, "success", {});
			});
		}).catch(function (e) {
			if (typeof opts.error === "function") opts.error({}, "error", e);
			d.reject({}, "error", e);
		});
		return d;
	};
	function shorthand(method, dataType) {
		return function (url, data, success, type) {
			if (typeof data === "function") { type = success; success = data; data = undefined; }
			return $.ajax({url: url, type: method, data: data, success: success, dataType: dataType || type});
		};
	}
	$.get = shorthand("GET");
	$.post = shorthand("POST");
	$.getJSON = shorthand("GET", "json");
	$.getScript = function (url, success) { return $.ajax({url: url, dataType: "script", success: success}); };
})`, false)

// newJQueryDeferred returns a minimal jQuery.Deferred(): resolve/reject fire
// synchronously, done/fail/always run at once if settled or queue otherwise,
// and then/promise return the same object so chains don't crash.
func newJQueryDeferred(runtime *goja.Runtime) func(goja.FunctionCall) *goja.Object {
	return func(call goja.FunctionCall) *goja.Object {
		deferred := runtime.NewObject()
		state := "pending"
		var settledArgs []goja.Value
		var doneCallbacks, failCallbacks []goja.Callable

		settle := func(newState string, args []goja.Value, callbacks *[]goja.Callable) {
			if state != "pending" {
				return
			}
			state = newState
			// Copy args: goja may reuse the Arguments slice after this call returns.
			settledArgs = append([]goja.Value(nil), args...)
			for _, fn := range *callbacks {
				_, _ = fn(goja.Undefined(), args...)
			}
			*callbacks = nil
		}

		addCallback := func(call goja.FunctionCall, matchesState string, callbacks *[]goja.Callable) {
			fn, ok := goja.AssertFunction(call.Argument(0))
			if !ok {
				return
			}
			if state == matchesState {
				_, _ = fn(goja.Undefined(), settledArgs...)
				return
			}
			if state == "pending" {
				*callbacks = append(*callbacks, fn)
			}
		}

		_ = deferred.Set("resolve", func(call goja.FunctionCall) goja.Value {
			settle("resolved", call.Arguments, &doneCallbacks)
			return deferred
		})
		_ = deferred.Set("reject", func(call goja.FunctionCall) goja.Value {
			settle("rejected", call.Arguments, &failCallbacks)
			return deferred
		})
		_ = deferred.Set("done", func(call goja.FunctionCall) goja.Value {
			addCallback(call, "resolved", &doneCallbacks)
			return deferred
		})
		_ = deferred.Set("fail", func(call goja.FunctionCall) goja.Value {
			addCallback(call, "rejected", &failCallbacks)
			return deferred
		})
		_ = deferred.Set("always", func(call goja.FunctionCall) goja.Value {
			addCallback(call, "resolved", &doneCallbacks)
			addCallback(call, "rejected", &failCallbacks)
			return deferred
		})
		_ = deferred.Set("then", func(call goja.FunctionCall) goja.Value {
			addCallback(call, "resolved", &doneCallbacks)
			return deferred
		})
		_ = deferred.Set("promise", func() *goja.Object { return deferred })
		_ = deferred.Set("state", func() string { return state })

		if fn, ok := goja.AssertFunction(call.Argument(0)); ok {
			_, _ = fn(goja.Undefined(), deferred)
		}
		return deferred
	}
}

// installMutationObserverStub adds a no-op MutationObserver, enough for the
// common "construct, observe, move on" usage.
func installMutationObserverStub(runtime *goja.Runtime) {
	_ = runtime.Set("MutationObserver", func(call goja.ConstructorCall) *goja.Object {
		obj := call.This
		_ = obj.Set("observe", func(goja.FunctionCall) goja.Value { return goja.Undefined() })
		_ = obj.Set("disconnect", func(goja.FunctionCall) goja.Value { return goja.Undefined() })
		_ = obj.Set("takeRecords", func(goja.FunctionCall) goja.Value { return runtime.NewArray() })
		return obj
	})
}

// installIntersectionObserverStub adds an IntersectionObserver whose
// observe(target) queues one callback reporting the target fully visible, run
// in the drain, so lazy-load libraries load without any layout.
func installIntersectionObserverStub(runtime *goja.Runtime, state *browserStubState) {
	_ = runtime.Set("IntersectionObserver", func(call goja.ConstructorCall) *goja.Object {
		obj := call.This
		callback, _ := goja.AssertFunction(call.Argument(0))

		_ = obj.Set("observe", func(call goja.FunctionCall) goja.Value {
			if callback == nil || len(call.Arguments) == 0 {
				return goja.Undefined()
			}
			target := call.Argument(0)
			state.queue(func() error {
				rect := runtime.ToValue(map[string]float64{
					"x": 0, "y": 0, "top": 0, "left": 0,
					"right": ViewportWidth, "bottom": ViewportHeight, "width": ViewportWidth, "height": ViewportHeight,
				})
				entry := runtime.NewObject()
				_ = entry.Set("target", target)
				_ = entry.Set("isIntersecting", true)
				_ = entry.Set("intersectionRatio", 1)
				_ = entry.Set("boundingClientRect", rect)
				_ = entry.Set("intersectionRect", rect)
				_ = entry.Set("rootBounds", rect)
				_ = entry.Set("time", float64(0))
				_, err := callback(goja.Undefined(), runtime.NewArray(entry), obj)
				return err
			})
			return goja.Undefined()
		})
		_ = obj.Set("unobserve", func(goja.FunctionCall) goja.Value { return goja.Undefined() })
		_ = obj.Set("disconnect", func(goja.FunctionCall) goja.Value { return goja.Undefined() })
		_ = obj.Set("takeRecords", func(goja.FunctionCall) goja.Value { return runtime.NewArray() })
		return obj
	})
}

// installIntlStub adds a minimal Intl, which goja lacks. format() returns
// plain string coercion; discovery only needs the call to succeed.
func installIntlStub(runtime *goja.Runtime) {
	intl := runtime.NewObject()

	stringFormatter := func(call goja.ConstructorCall) *goja.Object {
		obj := call.This
		_ = obj.Set("format", func(call goja.FunctionCall) goja.Value {
			if len(call.Arguments) == 0 {
				return runtime.ToValue("")
			}
			return runtime.ToValue(call.Argument(0).String())
		})
		_ = obj.Set("resolvedOptions", func() *goja.Object { return runtime.NewObject() })
		return obj
	}
	_ = intl.Set("NumberFormat", stringFormatter)
	_ = intl.Set("DateTimeFormat", stringFormatter)
	_ = intl.Set("Collator", func(call goja.ConstructorCall) *goja.Object {
		obj := call.This
		_ = obj.Set("compare", func(a, b string) int {
			switch {
			case a < b:
				return -1
			case a > b:
				return 1
			default:
				return 0
			}
		})
		return obj
	})
	_ = intl.Set("PluralRules", func(call goja.ConstructorCall) *goja.Object {
		obj := call.This
		_ = obj.Set("select", func(float64) string { return "other" })
		return obj
	})
	_ = runtime.Set("Intl", intl)
}

// installCryptoStub adds a minimal window.crypto: getRandomValues fills the
// array with non-cryptographic pseudo-random bytes, and subtle.digest
// resolves to a fixed-size buffer without hashing.
func installCryptoStub(runtime *goja.Runtime, window *goja.Object) {
	crypto := runtime.NewObject()
	_ = crypto.Set("getRandomValues", func(call goja.FunctionCall) goja.Value {
		if len(call.Arguments) == 0 {
			return goja.Undefined()
		}
		arr := call.Argument(0).ToObject(runtime)
		length := arr.Get("length")
		if length == nil || goja.IsUndefined(length) {
			return call.Argument(0)
		}
		n := int(length.ToInteger())
		for i := 0; i < n; i++ {
			_ = arr.Set(strconv.Itoa(i), rand.Intn(256))
		}
		return call.Argument(0)
	})
	_ = crypto.Set("randomUUID", func() string {
		return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x",
			rand.Uint32(), rand.Intn(0x10000), rand.Intn(0x10000), rand.Intn(0x10000), rand.Int63n(1<<48))
	})

	subtle := runtime.NewObject()
	_ = subtle.Set("digest", func(goja.FunctionCall) goja.Value {
		return resolvedPromise(runtime, runtime.NewArrayBuffer(make([]byte, 32)))
	})
	_ = crypto.Set("subtle", subtle)

	_ = runtime.Set("crypto", crypto)
	_ = window.Set("crypto", crypto)
}
