package jsengine

import (
	"context"
	"log"
)

// ScriptKind says whether a script's text was inline in the page or fetched
// from its src.
type ScriptKind string

const (
	InlineScript   ScriptKind = "inline"
	ExternalScript ScriptKind = "external"
)

// Script is one page script handed to a PageJSSession. PageURL is the page it
// runs on and ScriptURL the URL it was fetched from ("" for an inline
// script). Source is its text as received, which may not be UTF-8 (see
// Charset).
type Script struct {
	Kind      ScriptKind
	PageURL   string
	ScriptURL string
	Source    string
	// Defer is the parsed `defer` attribute, whatever the Kind. It only
	// affects external scripts, so callers ordering execution must also check
	// Kind == ExternalScript.
	Defer bool
	// Attrs is the <script> tag's attributes (names lowercased), exposed via
	// document.currentScript while the script runs. Loaders read their
	// configuration from their own tag, e.g. a site ID in a data-* attribute.
	Attrs map[string]string
	// Charset is Source's encoding when it is not UTF-8: the response's
	// charset for an external script, the page's for an inline one (see
	// SourceText). "" means windows-1252.
	Charset string
}

// DiscoveredURL is a URL found while running, or scanning the text of, a
// page's scripts. FromScript names what produced it: the script's URL,
// "inline", or "browser-lifecycle" for a URL found during a drain (see
// PageJSSession).
type DiscoveredURL struct {
	URL        string
	API        string // how it was found, e.g. "fetch", "xhr", "element.img.src", "static-scan"
	FromScript string
}

// MarkupKind says which parser a ScriptMarkup is for.
type MarkupKind string

const (
	MarkupHTML MarkupKind = "html"
	MarkupCSS  MarkupKind = "css"
)

// ScriptMarkup is HTML or CSS a page's scripts wrote (innerHTML,
// insertAdjacentHTML, document.write, a style or a stylesheet rule), which a
// browser would parse and fetch from.
type ScriptMarkup struct {
	Kind MarkupKind
	// API is where the script wrote it, e.g. "innerHTML" or "insertRule".
	API  string
	Text string
}

// ScriptNecessity is what the browser stubs observed one script do: a count
// per necessity signal (see Signal). Code outside this package uses it to
// decide whether the script is needed for each archival goal. An empty
// ScriptURL stands for all of the page's inline scripts together.
type ScriptNecessity struct {
	ScriptURL string
	Signals   map[Signal]int
	// Executed is true once the script ran. Failed means it errored, timed
	// out or panicked, so empty Signals reflect the engine's limits rather
	// than the script. TimedOut is the subset of Failed that ran out of the
	// script's own budget (not the crawl's deadline); the crawler stops
	// re-running such scripts.
	Executed bool
	Failed   bool
	TimedOut bool
}

// Result is what a PageJSSession found on one page. Errors holds script,
// fetch and drain failures; none of them stop the session.
type Result struct {
	URLs   []DiscoveredURL
	Errors []error
	// Necessity has an entry for each script that ran or had signals
	// attributed to it, sorted by script URL.
	Necessity []ScriptNecessity
	// Markup is the HTML and CSS the page's scripts wrote, up to
	// Options.MaxMarkupBytes; MarkupDropped counts writes left out past that.
	Markup        []ScriptMarkup
	MarkupDropped int
}

// Options configures a PageJSSession. TimeoutMs is each script's wall-clock
// budget (<= 0 uses 500). MaxURLs caps the URLs recorded from running scripts
// (<= 0 uses 1000); URLs found by scanning script text have their own cap.
// ErrorLogger, if set, logs every error in Result.Errors.
type Options struct {
	TimeoutMs   int
	MaxURLs     int
	ErrorLogger *log.Logger

	// MaxMarkupBytes bounds the script-written HTML and CSS kept for
	// Result.Markup; repeated text counts once. 0 keeps none.
	MaxMarkupBytes int
	// MaxRecursiveScripts caps how many external scripts injected by the
	// page's scripts are fetched and run (see OnDynamicScript). <= 0 runs
	// none.
	MaxRecursiveScripts int

	// DynamicScriptTimeoutMs is the budget for dynamically injected scripts
	// (e.g. a chunk loader's runtime), which are often large bundles that an
	// interpreter cannot finish within TimeoutMs. <= 0 uses TimeoutMs.
	DynamicScriptTimeoutMs int

	// DrainTimeoutMs is the wall-clock budget for each drain: the step after
	// scripts run in which the session fires DOMContentLoaded and load and
	// runs queued timers and callbacks (see PageJSSession.safeDrain). The
	// drain otherwise bounds only the number of tasks, so without this a
	// callback that never returns would hang the session's owner goroutine.
	// <= 0 uses TimeoutMs.
	DrainTimeoutMs int

	// ScriptWaitTimeoutMs bounds each wait for external-script fetches to
	// settle: first for the page's own scripts, then for each batch of
	// scripts they inject. Fetches still outstanding then are abandoned, so
	// one that never completes cannot park the owner goroutine forever.
	// <= 0 uses DefaultScriptWaitTimeoutMs.
	ScriptWaitTimeoutMs int

	// Context is the crawl's lifetime. Once done, the running script is
	// interrupted, remaining scripts and the drain are skipped, and every
	// wait ends, releasing any worker parked on the session. Nil never stops
	// early.
	Context context.Context

	// SkipScript is consulted just before an external script runs; true
	// skips it. OnScriptTimeout is called when one exceeds its budget.
	SkipScript      func(scriptURL string) bool
	OnScriptTimeout func(scriptURL string)

	// TimeoutFor, if set, can give an external script its own budget: a
	// positive result replaces TimeoutMs (or DynamicScriptTimeoutMs), e.g. for
	// slow consent-tool SDKs.
	TimeoutFor func(scriptURL string) int

	// Programs shares compiled external scripts across sessions (see
	// ProgramCache). Nil compiles each script in the session that runs it.
	Programs *ProgramCache

	// Slots bounds how many sessions run scripts at once, across every
	// session that shares it (see ExecutionSlots). Nil runs each session as
	// soon as its scripts are in.
	Slots *ExecutionSlots

	// OnDynamicScript is called when a page script injects an external
	// script (sets a script element's src, or attaches one that has it). It
	// returns true if the crawler will fetch the script and complete ticket,
	// which it must do later from another goroutine: the callback runs on
	// the owner goroutine that would run the script. false cancels ticket.
	OnDynamicScript func(scriptURL string, ticket *ExternalScriptTicket) bool

	// IsResourceCapturing reports whether a script's source looks like it
	// can load resources (network calls, src/href writes, script injection).
	// The page's own scripts after the last one that can are not executed
	// (see computeExecutionClosure), nor are injected scripts that cannot.
	// Nil executes every script.
	IsResourceCapturing func(source string) bool

	// FetchResource performs a real, bounded fetch for a script's GET
	// fetch()/XHR, sending the request headers the script set (names
	// lowercased). false falls back to a synthetic empty response.
	FetchResource func(rawURL string, headers map[string]string) (RealFetchResult, bool)
}

// RealFetchResult is what FetchResource returns for a real fetch()/XHR call.
type RealFetchResult struct {
	StatusCode  int
	ContentType string
	Body        []byte
}
