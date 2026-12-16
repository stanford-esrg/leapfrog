package modules

import (
	"strings"
	"testing"

	"leapfrog/modules/jsengine"
)

// TestEverySignalIsMapped guards necessityGoals' default: an unlisted signal
// serves no goal and argues for dropping, so a new jsengine signal must not
// go unmapped. It reads jsengine.AllSignals, which TestAllSignalsIsComplete
// keeps in step with the const block.
func TestEverySignalIsMapped(t *testing.T) {
	for _, signal := range jsengine.AllSignals {
		if len(necessityGoals[signal]) == 0 {
			t.Errorf("signal %q maps to no goal; an executed script emitting only it would be dropped", signal)
		}
	}

	if len(necessityGoals) != len(jsengine.AllSignals) {
		t.Errorf("necessityGoals has %d entries but jsengine declares %d signals -- "+
			"a new signal needs a mapping here", len(necessityGoals), len(jsengine.AllSignals))
	}
}

// executedScript returns a cleanly executed script with the given signals.
func executedScript(signals ...jsengine.Signal) ParsedOutcome {
	parsed := ParsedOutcome{
		Kind:               CandidateScript,
		Parsed:             true,
		HandedForExecution: true,
		Executed:           true,
		Signals:            map[jsengine.Signal]int{},
	}
	for _, signal := range signals {
		parsed.Signals[signal]++
	}
	return parsed
}

func scriptMeta() PageMetadata {
	return PageMetadata{
		URL:         "https://a.example/app.js",
		ContentType: "application/javascript",
	}
}

func withPostparseFiltering(t *testing.T) {
	t.Helper()
	original := PostparseFilteringEnabled
	PostparseFilteringEnabled = true
	t.Cleanup(func() { PostparseFilteringEnabled = original })
}

// withFullCoverage marks every goal as observed, so tests can exercise the
// signal-to-goal mapping without the coverage gate keeping everything.
func withFullCoverage(t *testing.T) {
	t.Helper()
	original := goalCoverage
	goalCoverage = map[Goal]bool{
		GoalTextual:     true,
		GoalVisual:      true,
		GoalStructural:  true,
		GoalInteractive: true,
	}
	t.Cleanup(func() { goalCoverage = original })
}

// withGoalUncovered marks every goal observed except goal, so gate tests do
// not depend on which goals are currently uncovered.
func withGoalUncovered(t *testing.T, goal Goal) {
	t.Helper()
	original := goalCoverage
	replacement := map[Goal]bool{
		GoalTextual:     true,
		GoalVisual:      true,
		GoalStructural:  true,
		GoalInteractive: true,
	}
	replacement[goal] = false
	goalCoverage = replacement
	t.Cleanup(func() { goalCoverage = original })
}

// TestNecessityRuleMapsSignalsToGoals checks the rule alone: each signal
// keeps a script for the goals it serves and no others. The coverage gate
// (goalCoverage) is tested separately, below.
func TestNecessityRuleMapsSignalsToGoals(t *testing.T) {
	withPostparseFiltering(t)
	withFullCoverage(t)

	cases := []struct {
		signal jsengine.Signal
		keeps  Goal
		drops  Goal
	}{
		{jsengine.SignalListener, GoalInteractive, GoalTextual},
		{jsengine.SignalDocumentWrite, GoalTextual, GoalVisual},
		{jsengine.SignalMediaSrc, GoalVisual, GoalTextual},
		{jsengine.SignalStylesheet, GoalVisual, GoalTextual},
		{jsengine.SignalLinkHref, GoalStructural, GoalTextual},
		{jsengine.SignalNetwork, GoalTextual, GoalVisual},
		{jsengine.SignalNavigation, GoalStructural, GoalTextual},
		{jsengine.SignalDOMInsert, GoalStructural, GoalTextual},
		{jsengine.SignalDOMRemove, GoalStructural, GoalTextual},
		{jsengine.SignalDOMText, GoalTextual, GoalStructural},
		{jsengine.SignalDOMStyle, GoalVisual, GoalTextual},
		{jsengine.SignalDOMAttr, GoalVisual, GoalTextual},
	}

	for _, testCase := range cases {
		t.Run(string(testCase.signal), func(t *testing.T) {
			parsed := executedScript(testCase.signal)

			keep, _ := FilterPostparse(scriptMeta(), parsed, GoalSet{testCase.keeps: true})
			if !keep {
				t.Errorf("%s should keep a script for the %s goal", testCase.signal, testCase.keeps)
			}

			keep, reason := FilterPostparse(scriptMeta(), parsed, GoalSet{testCase.drops: true})
			if keep {
				t.Errorf("%s should not keep a script for the %s goal alone", testCase.signal, testCase.drops)
			}
			if !strings.Contains(reason, string(testCase.signal)) {
				t.Errorf("drop reason should name the signal, got %q", reason)
			}
		})
	}
}

func TestNecessityRuleKeepsScriptInjectForEveryGoal(t *testing.T) {
	withPostparseFiltering(t)
	withFullCoverage(t)

	// Injecting a script loads code this engine never sees, so no goal can be
	// ruled out.
	parsed := executedScript(jsengine.SignalScriptInject)

	for _, goal := range []Goal{GoalTextual, GoalVisual, GoalStructural, GoalInteractive} {
		if keep, _ := FilterPostparse(scriptMeta(), parsed, GoalSet{goal: true}); !keep {
			t.Errorf("script-inject must keep a script for the %s goal", goal)
		}
	}
}

func TestNecessityRuleKeepsWhenAnySignalServesAnyActiveGoal(t *testing.T) {
	withPostparseFiltering(t)
	withFullCoverage(t)

	// One stub can emit several signals and one signal can serve several
	// goals, so a match anywhere in the set is enough.
	parsed := executedScript(jsengine.SignalDOMStyle, jsengine.SignalDOMText)

	for _, goal := range []Goal{GoalTextual, GoalVisual} {
		if keep, _ := FilterPostparse(scriptMeta(), parsed, GoalSet{goal: true}); !keep {
			t.Errorf("a script emitting both signals must be kept for %s", goal)
		}
	}

	if keep, _ := FilterPostparse(scriptMeta(), parsed, GoalSet{GoalInteractive: true}); keep {
		t.Error("neither signal serves the interactive goal")
	}
}

func TestNecessityRuleKeepGuards(t *testing.T) {
	withPostparseFiltering(t)
	withFullCoverage(t)

	// Would be dropped: its only signal serves no active goal.
	dropped := executedScript(jsengine.SignalDOMStyle)
	goals := GoalSet{GoalTextual: true}

	if keep, _ := FilterPostparse(scriptMeta(), dropped, goals); keep {
		t.Fatal("test precondition: this script should be droppable")
	}

	t.Run("no goals", func(t *testing.T) {
		if keep, _ := FilterPostparse(scriptMeta(), dropped, nil); !keep {
			t.Error("with no goals there is nothing to weigh a script against")
		}
	})

	t.Run("not a script", func(t *testing.T) {
		meta := scriptMeta()
		meta.ContentType = "image/png"
		if keep, _ := FilterPostparse(meta, dropped, goals); !keep {
			t.Error("only scripts are judged on behaviour")
		}
	})

	t.Run("never executed", func(t *testing.T) {
		parsed := dropped
		parsed.Executed = false
		if keep, _ := FilterPostparse(scriptMeta(), parsed, goals); !keep {
			t.Error("a script that never ran left no evidence, so it must be kept")
		}
	})

	t.Run("execution failed", func(t *testing.T) {
		parsed := dropped
		parsed.ExecutionFailed = true
		if keep, _ := FilterPostparse(scriptMeta(), parsed, goals); !keep {
			t.Error("a failed script reflects the engine's limits, not the script's")
		}
	})

	t.Run("filtering disabled", func(t *testing.T) {
		PostparseFilteringEnabled = false
		defer func() { PostparseFilteringEnabled = true }()

		if keep, _ := FilterPostparse(scriptMeta(), dropped, goals); !keep {
			t.Error("disabled post-parse filtering must keep everything")
		}
	})
}

func TestDescribeSignalsIsStableAndNamesCounts(t *testing.T) {
	signals := map[jsengine.Signal]int{
		jsengine.SignalDOMText:   2,
		jsengine.SignalDOMInsert: 1,
	}

	got := describeSignals(signals)
	if got != "dom-insert=1 dom-text=2" {
		t.Errorf("describeSignals = %q", got)
	}

	for i := 0; i < 20; i++ {
		if describeSignals(signals) != got {
			t.Fatal("describeSignals must be stable so a drop is reproducible from the log")
		}
	}

	if describeSignals(nil) != "none" {
		t.Errorf("empty signal set = %q, want none", describeSignals(nil))
	}
}

// ---------- the coverage gate ----------

func TestCoverageGateBlocksADropForAnUnobservedGoal(t *testing.T) {
	withPostparseFiltering(t)
	withGoalUncovered(t, GoalInteractive)

	// With interactivity unobserved, a lack of interactive signals proves
	// nothing, so the script is kept.
	parsed := executedScript(jsengine.SignalDOMStyle)

	keep, reason := FilterPostparse(scriptMeta(), parsed, GoalSet{GoalInteractive: true})
	if !keep {
		t.Fatal("an uncovered goal must block the drop")
	}
	if !strings.Contains(reason, "coverage incomplete") {
		t.Errorf("reason should say coverage blocked it, got %q", reason)
	}
}

func TestCoverageGateAllowsADropWhenEveryActiveGoalIsCovered(t *testing.T) {
	withPostparseFiltering(t)

	parsed := executedScript(jsengine.SignalDOMStyle)

	if keep, _ := FilterPostparse(scriptMeta(), parsed, GoalSet{GoalTextual: true}); keep {
		t.Error("textual coverage is complete, so a drop is justified here")
	}
}

func TestCoverageGateBlocksIfAnyActiveGoalIsUncovered(t *testing.T) {
	withPostparseFiltering(t)

	parsed := executedScript(jsengine.SignalDOMStyle)

	// With every goal covered (the default goalCoverage), this keep comes from
	// dom-style serving the visual goal, not from the gate;
	// TestCoverageGateBlocksADropForAnUnobservedGoal isolates the gate with
	// withGoalUncovered.
	goals := GoalSet{GoalStructural: true, GoalVisual: true}

	if keep, _ := FilterPostparse(scriptMeta(), parsed, goals); !keep {
		t.Error("a single uncovered goal in the set must block the drop")
	}
}

func TestLivenessSignalsKeepAScriptForEveryGoal(t *testing.T) {
	withPostparseFiltering(t)
	withFullCoverage(t)

	// These say a script left work behind without saying what it serves, so
	// no goal can rule it out.
	for _, signal := range []jsengine.Signal{
		jsengine.SignalGlobalDefine,
		jsengine.SignalDeferredWork,
		jsengine.SignalComponentDefine,
	} {
		parsed := executedScript(signal)

		for _, goal := range allGoals {
			if keep, _ := FilterPostparse(scriptMeta(), parsed, GoalSet{goal: true}); !keep {
				t.Errorf("%s must keep a script for the %s goal", signal, goal)
			}
		}
	}
}
