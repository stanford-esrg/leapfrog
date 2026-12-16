package modules

import (
	"fmt"
	"sync"

	"leapfrog/modules/jsengine"
)

// ScriptArchiveRegistry holds one page's script archival decisions until that
// page's JavaScript has run, since scripts are judged on what they did and
// execution happens after the fetching worker has returned. One registry per
// page, created only when post-parse filtering (goal-based filtering of
// parsed responses; see FilterPostparse) is on.
type ScriptArchiveRegistry struct {
	pageURL string
	goals   GoalSet

	mu      sync.Mutex
	pending map[string]pendingScript
	swept   bool
}

type pendingScript struct {
	decision *ArchiveDecision
	meta     PageMetadata
	parsed   ParsedOutcome
}

// NewScriptArchiveRegistry returns an empty registry for the page at pageURL,
// whose scripts are judged against goals.
func NewScriptArchiveRegistry(pageURL string, goals GoalSet) *ScriptArchiveRegistry {
	return &ScriptArchiveRegistry{
		pageURL: pageURL,
		goals:   goals,
		pending: make(map[string]pendingScript),
	}
}

// Hand transfers one script's archival decision to this page and reports
// whether it was taken. On false (already swept, or URL already handed over)
// the caller still owns the decision and must resolve it.
func (r *ScriptArchiveRegistry) Hand(
	scriptURL string,
	decision *ArchiveDecision,
	meta PageMetadata,
	parsed ParsedOutcome,
) bool {
	if r == nil || decision == nil || scriptURL == "" {
		return false
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	if r.swept {
		return false
	}
	if _, exists := r.pending[scriptURL]; exists {
		return false
	}

	r.pending[scriptURL] = pendingScript{
		decision: decision,
		meta:     meta,
		parsed:   parsed,
	}

	return true
}

// Sweep settles every held decision using the evidence from the page's JS
// session: the necessity signals (behaviours such as writing text or
// restyling) that the stub DOM attributed to each script. Called once, when
// the session completes. Scripts absent from the result never ran and are
// kept.
func (r *ScriptArchiveRegistry) Sweep(result jsengine.Result) {
	if r == nil {
		return
	}

	evidence := make(map[string]jsengine.ScriptNecessity, len(result.Necessity))
	for _, entry := range result.Necessity {
		if entry.ScriptURL != "" {
			evidence[entry.ScriptURL] = entry
		}
	}

	r.mu.Lock()
	if r.swept {
		r.mu.Unlock()
		return
	}
	r.swept = true
	pending := r.pending
	r.pending = nil
	goals := r.goals
	pageURL := r.pageURL
	r.mu.Unlock()

	// Resolving can block on the WARC writer pool, so it runs unlocked.
	for scriptURL, script := range pending {
		parsed := script.parsed

		if entry, found := evidence[scriptURL]; found {
			parsed.Executed = entry.Executed
			parsed.ExecutionFailed = entry.Failed
			parsed.Signals = entry.Signals
		}

		keep, reason := FilterPostparse(script.meta, parsed, goals)
		script.decision.Resolve(keep)

		if !keep {
			fmt.Fprintf(Stdout,
				"postparse-filtered page=%s script=%s reason=%s\n",
				pageURL,
				scriptURL,
				reason,
			)
		}
	}
}

// Pending reports how many decisions are still outstanding.
func (r *ScriptArchiveRegistry) Pending() int {
	if r == nil {
		return 0
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.pending)
}
