package modules

import (
	"fmt"
	"sync"
	"testing"

	"leapfrog/modules/jsengine"
)

// handOne registers a record with the ledger and hands its decision to the
// registry, returning the record so a test can assert on its fate.
func handOne(
	t *testing.T,
	ledger *ArchiveLedger,
	registry *ScriptArchiveRegistry,
	scriptURL string,
) *fakeRecord {
	t.Helper()

	record := newRecord(scriptURL, "console.log(1)")
	decision := ledger.RegisterFirstCapture("sha1:"+scriptURL, record)

	meta := PageMetadata{URL: scriptURL, ContentType: "application/javascript"}
	parsed := ParsedOutcome{Kind: CandidateScript, Parsed: true, HandedForExecution: true}

	if !registry.Hand(scriptURL, decision, meta, parsed) {
		t.Fatalf("registry refused to take %s", scriptURL)
	}

	return record
}

func necessityResult(entries ...jsengine.ScriptNecessity) jsengine.Result {
	return jsengine.Result{Necessity: entries}
}

func ranWithSignals(scriptURL string, signals ...jsengine.Signal) jsengine.ScriptNecessity {
	entry := jsengine.ScriptNecessity{
		ScriptURL: scriptURL,
		Executed:  true,
		Signals:   map[jsengine.Signal]int{},
	}
	for _, signal := range signals {
		entry.Signals[signal]++
	}
	return entry
}

// ---------- registry behaviour ----------

func TestRegistryKeepsAScriptWhoseBehaviourServesAnActiveGoal(t *testing.T) {
	withPostparseFiltering(t)

	ledger := newTestLedger(t)
	registry := NewScriptArchiveRegistry("https://page.example/", GoalSet{GoalTextual: true})

	record := handOne(t, ledger, registry, "https://a.example/app.js")

	if calls := record.terminalCalls(); calls != 0 {
		t.Fatalf("record settled before the page's JS ran: %d calls", calls)
	}

	registry.Sweep(necessityResult(
		ranWithSignals("https://a.example/app.js", jsengine.SignalDOMText),
	))

	if submitted, discarded := record.counts(); submitted != 1 || discarded != 0 {
		t.Errorf("submitted=%d discarded=%d, want the record archived", submitted, discarded)
	}
}

func TestRegistryDropsAScriptWhoseBehaviourServesNoActiveGoal(t *testing.T) {
	withPostparseFiltering(t)

	ledger := newTestLedger(t)
	registry := NewScriptArchiveRegistry("https://page.example/", GoalSet{GoalTextual: true})

	record := handOne(t, ledger, registry, "https://a.example/app.js")

	registry.Sweep(necessityResult(
		ranWithSignals("https://a.example/app.js", jsengine.SignalDOMStyle),
	))

	// Dropped means held by the ledger, not discarded, until nothing can
	// still need the payload.
	if calls := record.terminalCalls(); calls != 0 {
		t.Fatalf("a dropped record should be held, got %d terminal calls", calls)
	}

	ledger.FlushPending(true)

	if submitted, discarded := record.counts(); submitted != 0 || discarded != 1 {
		t.Errorf("submitted=%d discarded=%d, want the record discarded", submitted, discarded)
	}
}

func TestRegistryKeepsAScriptTheSessionNeverRan(t *testing.T) {
	withPostparseFiltering(t)

	ledger := newTestLedger(t)
	registry := NewScriptArchiveRegistry("https://page.example/", GoalSet{GoalTextual: true})

	record := handOne(t, ledger, registry, "https://a.example/app.js")

	// No entry means the session never ran the script: it fell outside the
	// execution closure (see jsengine's computeExecutionClosure) or was never
	// reached. That is not evidence that it does nothing.
	registry.Sweep(necessityResult())

	if submitted, _ := record.counts(); submitted != 1 {
		t.Errorf("a script that never ran must be kept, submitted=%d", submitted)
	}
}

func TestRegistryKeepsAScriptThatFailed(t *testing.T) {
	withPostparseFiltering(t)

	ledger := newTestLedger(t)
	registry := NewScriptArchiveRegistry("https://page.example/", GoalSet{GoalTextual: true})

	record := handOne(t, ledger, registry, "https://a.example/app.js")

	entry := ranWithSignals("https://a.example/app.js")
	entry.Failed = true
	registry.Sweep(necessityResult(entry))

	if submitted, _ := record.counts(); submitted != 1 {
		t.Errorf("a failed script reflects the engine's limits, submitted=%d", submitted)
	}
}

func TestRegistrySweepIsIdempotent(t *testing.T) {
	withPostparseFiltering(t)

	ledger := newTestLedger(t)
	registry := NewScriptArchiveRegistry("https://page.example/", GoalSet{GoalTextual: true})

	record := handOne(t, ledger, registry, "https://a.example/app.js")

	result := necessityResult(
		ranWithSignals("https://a.example/app.js", jsengine.SignalDOMText),
	)
	registry.Sweep(result)
	registry.Sweep(result)

	if calls := record.terminalCalls(); calls != 1 {
		t.Errorf("record got %d terminal calls across two sweeps, want 1", calls)
	}
}

func TestRegistryRefusesToTakeAScriptAfterSweeping(t *testing.T) {
	withPostparseFiltering(t)

	ledger := newTestLedger(t)
	registry := NewScriptArchiveRegistry("https://page.example/", GoalSet{GoalTextual: true})

	registry.Sweep(necessityResult())

	// A late dynamic script: the caller must keep ownership, or the record is
	// stranded.
	record := newRecord("https://a.example/late.js", "x")
	decision := ledger.RegisterFirstCapture("sha1:late", record)

	if registry.Hand("https://a.example/late.js", decision, PageMetadata{}, ParsedOutcome{}) {
		t.Fatal("a swept registry must refuse new scripts")
	}

	decision.Resolve(true)
	if submitted, _ := record.counts(); submitted != 1 {
		t.Errorf("submitted=%d, want the caller's own resolve to have archived it", submitted)
	}
}

func TestRegistryRefusesADuplicateScriptURL(t *testing.T) {
	withPostparseFiltering(t)

	ledger := newTestLedger(t)
	registry := NewScriptArchiveRegistry("https://page.example/", GoalSet{GoalTextual: true})

	handOne(t, ledger, registry, "https://a.example/app.js")

	second := newRecord("https://a.example/app.js", "y")
	decision := ledger.RegisterFirstCapture("sha1:second", second)

	// Taking it would overwrite the first entry and strand its decision.
	if registry.Hand("https://a.example/app.js", decision, PageMetadata{}, ParsedOutcome{}) {
		t.Fatal("a second hand for the same script URL must be refused")
	}

	decision.Resolve(true)
	if submitted, _ := second.counts(); submitted != 1 {
		t.Errorf("submitted=%d, want the caller to have resolved it", submitted)
	}
}

func TestNilRegistryIsInert(t *testing.T) {
	var registry *ScriptArchiveRegistry

	if registry.Hand("https://a.example/app.js", nil, PageMetadata{}, ParsedOutcome{}) {
		t.Error("a nil registry should take nothing")
	}
	registry.Sweep(necessityResult())
	if registry.Pending() != 0 {
		t.Error("a nil registry holds nothing")
	}
}

// ---------- concurrent hands against one sweep ----------

func TestRegistryUnderConcurrentHandsAndOneSweep(t *testing.T) {
	withPostparseFiltering(t)

	ledger := NewArchiveLedger(0)
	ledger.OnError = func(err error) { t.Errorf("unexpected ledger error: %v", err) }

	registry := NewScriptArchiveRegistry("https://page.example/", GoalSet{GoalTextual: true})

	const scripts = 24

	records := make([]*fakeRecord, scripts)
	var wg sync.WaitGroup

	for i := 0; i < scripts; i++ {
		scriptURL := fmt.Sprintf("https://a.example/%d.js", i)
		record := newRecord(scriptURL, "console.log(1)")
		records[i] = record
		decision := ledger.RegisterFirstCapture(fmt.Sprintf("sha1:%d", i), record)

		wg.Add(1)
		go func() {
			defer wg.Done()

			meta := PageMetadata{URL: scriptURL, ContentType: "application/javascript"}
			parsed := ParsedOutcome{Kind: CandidateScript, Parsed: true, HandedForExecution: true}

			// As in the worker: if the page refuses it, the caller resolves.
			if !registry.Hand(scriptURL, decision, meta, parsed) {
				decision.Resolve(true)
			}
		}()
	}

	// The sweep races the hands, as a completing session races its workers.
	wg.Add(1)
	go func() {
		defer wg.Done()

		entries := make([]jsengine.ScriptNecessity, 0, scripts)
		for i := 0; i < scripts; i++ {
			entries = append(entries, ranWithSignals(
				fmt.Sprintf("https://a.example/%d.js", i),
				jsengine.SignalDOMText,
			))
		}
		registry.Sweep(necessityResult(entries...))
	}()

	wg.Wait()
	ledger.FlushPending(true)

	for i, record := range records {
		if calls := record.terminalCalls(); calls != 1 {
			t.Errorf("script %d got %d terminal calls, want exactly 1", i, calls)
		}
	}
	if registry.Pending() != 0 {
		t.Errorf("registry still holds %d decisions", registry.Pending())
	}
}

// ---------- end to end through a real JS session ----------

// runScriptThroughSession runs source as an external script in a real session
// and sweeps the registry on completion, as processPageJavaScript does.
func runScriptThroughSession(t *testing.T, registry *ScriptArchiveRegistry, scriptURL, source string) {
	t.Helper()

	session := jsengine.NewPageJSSession(
		"https://page.example/",
		jsengine.Options{TimeoutMs: 1000, DrainTimeoutMs: 1000, MaxURLs: 100},
		func(result jsengine.Result) { registry.Sweep(result) },
	)

	ticket, err := session.ExpectExternalScript(scriptURL, 0)
	if err != nil {
		t.Fatalf("ExpectExternalScript: %v", err)
	}

	if err := ticket.Complete(
		jsengine.Script{PageURL: "https://page.example/", ScriptURL: scriptURL, Source: source},
		true,
		nil,
	); err != nil {
		t.Fatalf("Complete: %v", err)
	}

	session.Seal()
	session.Wait()
}

func TestEndToEndScriptIsJudgedOnWhatItActuallyDid(t *testing.T) {
	withPostparseFiltering(t)

	const scriptURL = "https://a.example/writes-text.js"
	const source = `document.body.textContent = "hello";`

	t.Run("kept for the goal it serves", func(t *testing.T) {
		ledger := newTestLedger(t)
		registry := NewScriptArchiveRegistry("https://page.example/", GoalSet{GoalTextual: true})
		record := handOne(t, ledger, registry, scriptURL)

		runScriptThroughSession(t, registry, scriptURL, source)

		if submitted, _ := record.counts(); submitted != 1 {
			t.Errorf("a script that writes text must be archived for a textual goal, submitted=%d", submitted)
		}
	})

	t.Run("dropped for a goal it does not serve", func(t *testing.T) {
		ledger := newTestLedger(t)
		registry := NewScriptArchiveRegistry("https://page.example/", GoalSet{GoalStructural: true})
		record := handOne(t, ledger, registry, scriptURL)

		runScriptThroughSession(t, registry, scriptURL, source)
		ledger.FlushPending(true)

		if submitted, discarded := record.counts(); submitted != 0 || discarded != 1 {
			t.Errorf("submitted=%d discarded=%d, want it dropped for a structural-only goal",
				submitted, discarded)
		}
	})
}

func TestEndToEndInertScriptIsKeptOnlyBecauseNothingWasObserved(t *testing.T) {
	withPostparseFiltering(t)

	// A clean run that records no signals is dropped, although that verdict
	// is not yet known to be safe: the stubs may miss what a script did.
	const scriptURL = "https://a.example/inert.js"

	ledger := newTestLedger(t)
	registry := NewScriptArchiveRegistry("https://page.example/", GoalSet{GoalTextual: true})
	record := handOne(t, ledger, registry, scriptURL)

	runScriptThroughSession(t, registry, scriptURL, `var x = 1 + 1;`)
	ledger.FlushPending(true)

	if submitted, discarded := record.counts(); submitted != 0 || discarded != 1 {
		t.Errorf("submitted=%d discarded=%d -- if this changed, the coverage gate landed",
			submitted, discarded)
	}
}
