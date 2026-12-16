package modules

import (
	"sync"
	"sync/atomic"

	"leapfrog/modules/jsengine"
)

// ScriptStats counts how far scripts get through the JS engine's funnel, from
// fetched to executed. The share of fetched scripts that execute bounds what
// a behaviour-based filter could drop, since a script that never runs leaves
// no evidence.
//
// Which of a page's scripts run is decided by computeExecutionClosure
// (jsengine/session.go): only those up to the last one that looks
// resource-capturing. The counters are run-wide and atomic, and read once at
// the end.
var ScriptStats scriptExecutionStats

type scriptExecutionStats struct {
	// Fetched counts responses with a JavaScript content type.
	Fetched atomic.Int64

	// HandedForExecution counts scripts passed to a page's JS session with
	// execute set; DeclinedByWorker counts those passed with it clear.
	HandedForExecution atomic.Int64
	DeclinedByWorker   atomic.Int64

	// Executed counts external scripts a session ran; Failed those that
	// errored, timed out or panicked, whose empty signal sets say nothing.
	Executed atomic.Int64
	Failed   atomic.Int64

	// InlineExecuted counts inline scripts run, showing whether a page's JS
	// ran at all.
	InlineExecuted atomic.Int64

	// For external scripts another page already fetched: CacheServed counts
	// those run from the script cache at once, CacheAwaited those run once an
	// in-flight fetch delivered them, CacheMissed those with no source.
	CacheServed  atomic.Int64
	CacheAwaited atomic.Int64
	CacheMissed  atomic.Int64

	// Scripts not re-run from the cache: ads and trackers (SkippedAd) and
	// scripts that repeatedly timed out on other pages (SkippedSlow; see
	// SlowScripts).
	// SkippedConsent counts consent scripts skipped on a site's later pages
	// (see ConsentScripts).
	SkippedAd      atomic.Int64
	SkippedSlow    atomic.Int64
	SkippedConsent atomic.Int64

	// Markup written by scripts (see routeScriptMarkup): HTML and CSS texts,
	// candidates extracted, and writes dropped past a page's byte bound.
	MarkupHTML       atomic.Int64
	MarkupCSS        atomic.Int64
	MarkupCandidates atomic.Int64
	MarkupDropped    atomic.Int64

	// PagesWithScripts counts pages with at least one script;
	// PagesNothingExecuted those where none ran (an empty execution closure).
	PagesWithScripts     atomic.Int64
	PagesNothingExecuted atomic.Int64

	// signalCounts counts each necessity signal observed across the scripts
	// that ran. A necessity signal is a behaviour the stub DOM saw a script
	// perform, such as adding an event listener or setting a media source
	// (see jsengine.Signal); necessityGoals maps signals to goals.
	signalCounts sync.Map // jsengine.Signal -> *atomic.Int64
}

// noteScriptFetched records a JavaScript response reaching a worker.
func noteScriptFetched() { ScriptStats.Fetched.Add(1) }

// noteScriptHanded records whether a fetched script was passed for execution.
func noteScriptHanded(execute bool) {
	if execute {
		ScriptStats.HandedForExecution.Add(1)
		return
	}
	ScriptStats.DeclinedByWorker.Add(1)
}

// noteSessionResult folds one page's JS result into the run totals.
// scriptsParsed is how many scripts (inline and external) the page yielded.
func noteSessionResult(scriptsParsed int, result jsengine.Result) {
	if scriptsParsed > 0 {
		ScriptStats.PagesWithScripts.Add(1)
	}

	executedAny := false

	for _, entry := range result.Necessity {
		if !entry.Executed {
			continue
		}

		executedAny = true

		if entry.ScriptURL == "" {
			ScriptStats.InlineExecuted.Add(1)
		} else {
			ScriptStats.Executed.Add(1)
		}

		if entry.Failed {
			ScriptStats.Failed.Add(1)
		}

		for signal, count := range entry.Signals {
			ScriptStats.noteSignal(signal, int64(count))
		}
	}

	if scriptsParsed > 0 && !executedAny {
		ScriptStats.PagesNothingExecuted.Add(1)
	}
}

func (s *scriptExecutionStats) noteSignal(signal jsengine.Signal, count int64) {
	value, _ := s.signalCounts.LoadOrStore(signal, new(atomic.Int64))
	value.(*atomic.Int64).Add(count)
}

// SignalTotals returns how often each signal was observed over the run.
func (s *scriptExecutionStats) SignalTotals() map[jsengine.Signal]int64 {
	out := map[jsengine.Signal]int64{}

	s.signalCounts.Range(func(key, value any) bool {
		out[key.(jsengine.Signal)] = value.(*atomic.Int64).Load()
		return true
	})

	return out
}
