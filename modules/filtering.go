package modules

import (
	"fmt"
	"sort"
	"strings"

	"leapfrog/modules/jsengine"
)

// Filtering runs in two stages:
//
//	pre-fetch   between discovery and the request; a filtered resource costs
//	            nothing, but whatever it would have referenced is lost
//	post-parse  after parsing, so the decision can use the content; costs
//	            bandwidth and holds the record in a temp file until decided
//
// There is no stage on the response head alone: gowarc's DiscardHook runs
// after the body is read and lacks the URL and goals, and post-parse sees
// everything it would.
//
// These are run-wide settings, set once at startup. Both default to false.
var (
	PrefetchFilteringEnabled  = false
	PostparseFilteringEnabled = false
)

// ShouldFetchResource applies the pre-fetch policies (ad/tracker blocking and
// goal filtering). Every discovery path calls it. Enqueue's call is the one
// that cannot be bypassed; the others are early exits that let the caller log
// the rule. The string is the drop reason, for the crawl log. An empty
// candidate.Kind is inferred from the URL.
func ShouldFetchResource(candidate FetchCandidate, goals GoalSet) (bool, string) {
	// Ad/tracker blocking comes before the goal-filtering toggle so it still
	// applies when goal filtering is off.
	if blocked, rule := adOrTrackerVerdict(candidate.URL, candidate.InitiatorURL); blocked {
		return false, "ad-or-tracker:" + rule
	}

	if !PrefetchFilteringEnabled {
		return true, ""
	}

	if len(goals) == 0 {
		return true, ""
	}

	// Pages are only ad-checked: following them is how the crawl reaches
	// further pages, so goal-filtering them on a visual- or interactive-only
	// crawl would reduce the run to its seeds.
	if candidate.Kind == CandidatePage {
		return true, ""
	}

	// JS-discovered URLs carry no kind, and every classifier keys off it.
	// candidate is a copy, so the inferred kind is not returned to the caller.
	if candidate.Kind == "" {
		candidate.Kind = inferCandidateKind(candidate.URL)
	}

	if !IsResourceImportant(candidate, goals) {
		return false, "kind=" + string(candidate.Kind) + " serves no active goal"
	}

	return true, ""
}

// ParsedOutcome summarises what parsing a response produced, for
// FilterPostparse.
type ParsedOutcome struct {
	// Kind is the resource kind the task was fetched as.
	Kind CandidateKind

	// Parsed is false for leaf resources (images, fonts, video) that are
	// archived without being parsed.
	Parsed bool

	// CandidatesFound is how many fetchable URLs the parse yielded.
	CandidatesFound int

	// HandedForExecution reports that the response was passed to a page's JS
	// session. The session runs asynchronously, so this does not mean it ran.
	HandedForExecution bool

	// Executed, ExecutionFailed and Signals are set by
	// ScriptArchiveRegistry.Sweep once the page's JS session has finished.
	// ExecutionFailed separates "the script does nothing" from "the engine
	// could not tell". Signals counts the necessity signals the script
	// emitted (see necessityGoals).
	Executed        bool
	ExecutionFailed bool
	Signals         map[jsengine.Signal]int
}

// necessityGoals maps each necessity signal to the archival goals it serves.
// A necessity signal (jsengine.Signal) is a behaviour the stub DOM saw a
// script perform while it ran, such as inserting a node or adding an event
// listener. A script is kept if any of its signals serves an active goal.
//
// SignalScriptInject maps to every goal because the injected code is never
// seen. Every signal the engine emits must be listed (TestEverySignalIsMapped),
// since an unlisted signal serves no goal.
var necessityGoals = map[jsengine.Signal][]Goal{
	jsengine.SignalDOMInsert:     {GoalStructural, GoalVisual},
	jsengine.SignalDOMRemove:     {GoalStructural, GoalVisual},
	jsengine.SignalDOMText:       {GoalTextual},
	jsengine.SignalDOMStyle:      {GoalVisual},
	jsengine.SignalDOMAttr:       {GoalVisual, GoalStructural},
	jsengine.SignalListener:      {GoalInteractive},
	jsengine.SignalDocumentWrite: {GoalTextual, GoalStructural},
	jsengine.SignalMediaSrc:      {GoalVisual},
	jsengine.SignalStylesheet:    {GoalVisual},
	jsengine.SignalLinkHref:      {GoalStructural},
	jsengine.SignalNavigation:    {GoalStructural},
	jsengine.SignalNetwork:       {GoalTextual, GoalInteractive},
	jsengine.SignalScriptInject:  allGoals,

	// Deferred or installed work shows the script is not inert without saying
	// what it serves, so these act as keep markers.
	jsengine.SignalGlobalDefine:    allGoals,
	jsengine.SignalDeferredWork:    allGoals,
	jsengine.SignalComponentDefine: allGoals,
}

var allGoals = []Goal{GoalTextual, GoalVisual, GoalStructural, GoalInteractive}

// goalCoverage records which goals the stubs observe well enough that a
// script's silence about them justifies a drop. An uncovered active goal
// blocks the drop: silence about a behaviour the stubs cannot see proves
// nothing, so the script is kept. A goal missing from the map is uncovered.
var goalCoverage = map[Goal]bool{
	GoalStructural: true,
	GoalTextual:    true,

	// Covers both addEventListener and `el.onclick = fn`.
	GoalInteractive: true,

	// Covers DOM and style changes, stylesheets and media sources. Canvas is
	// deliberately unstubbed, so a script that paints only to a canvas is
	// still invisible.
	GoalVisual: true,
}

// uncoveredGoal returns an active goal this engine cannot claim to observe,
// and whether there is one.
func uncoveredGoal(goals GoalSet) (Goal, bool) {
	// Sorted so the logged reason is stable.
	names := make([]string, 0, len(goals))
	for goal, active := range goals {
		if active {
			names = append(names, string(goal))
		}
	}
	sort.Strings(names)

	for _, name := range names {
		if !goalCoverage[Goal(name)] {
			return Goal(name), true
		}
	}

	return "", false
}

// FilterPostparse decides whether a parsed response should be archived. Only
// scripts are judged, from the signals the stubs observed while they ran;
// everything else is kept. The caller applies the verdict with
// ArchiveDecision.Resolve (archive_ledger.go), which also settles any revisit
// records waiting on this one (WARC records that point to an identical
// earlier capture instead of repeating its body). The reason string is for
// the crawl log.
func FilterPostparse(meta PageMetadata, parsed ParsedOutcome, goals GoalSet) (bool, string) {
	if !PostparseFilteringEnabled {
		return true, ""
	}

	if len(goals) == 0 {
		return true, ""
	}

	// Keyed off the content type because JS-discovered scripts have no kind.
	if !IsJavaScriptContentType(meta.ContentType) {
		return true, ""
	}

	// A script that never ran or failed says nothing about itself; keep it.
	if !parsed.Executed {
		return true, "script not executed"
	}
	if parsed.ExecutionFailed {
		return true, "script execution failed"
	}

	for signal := range parsed.Signals {
		for _, goal := range necessityGoals[signal] {
			if goals.Has(goal) {
				return true, ""
			}
		}
	}

	// Silence only justifies a drop for goals the stubs actually observe.
	if goal, uncovered := uncoveredGoal(goals); uncovered {
		return true, "stub coverage incomplete for " + string(goal)
	}

	return false, "no active goal served, signals: " + describeSignals(parsed.Signals)
}

// describeSignals renders a signal set for the crawl log in sorted order.
func describeSignals(signals map[jsengine.Signal]int) string {
	if len(signals) == 0 {
		return "none"
	}

	names := make([]string, 0, len(signals))
	for signal := range signals {
		names = append(names, string(signal))
	}
	sort.Strings(names)

	var b strings.Builder
	for i, name := range names {
		if i > 0 {
			b.WriteString(" ")
		}
		fmt.Fprintf(&b, "%s=%d", name, signals[jsengine.Signal(name)])
	}

	return b.String()
}
