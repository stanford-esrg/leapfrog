package modules

import (
	"slices"
	"strings"
	"testing"
)

// An unset --goals flag must give an empty GoalSet ("fetch everything"), not
// one containing Goal(""), since strings.Split("", ",") returns {""}.
func TestParseGoalsEmptyFlag(t *testing.T) {
	goals := ParseGoals(strings.Split("", ","))

	if len(goals) != 0 {
		t.Fatalf("ParseGoals(empty flag) = %v, want empty set", goals)
	}

	for _, kind := range []CandidateKind{
		CandidateScript, CandidateStylesheet, CandidateImage,
		CandidateMedia, CandidateFont, CandidateSubtitle,
	} {
		candidate := FetchCandidate{Kind: kind}
		if !IsResourceImportant(candidate, goals) {
			t.Errorf("IsResourceImportant(kind=%s, empty goals) = false, want true (backward-compat default)", kind)
		}
	}
}

func TestParseGoalsKnownAndUnknownTokens(t *testing.T) {
	goals := ParseGoals([]string{" Visual ", "bogus", "interactive", ""})

	if !goals.Has(GoalVisual) || !goals.Has(GoalInteractive) {
		t.Fatalf("ParseGoals did not pick up known tokens: %v", goals)
	}
	if len(goals) != 2 {
		t.Fatalf("ParseGoals picked up unexpected tokens: %v", goals)
	}
}

// Checks every kind against every goal, to catch a classifier wired to the
// wrong goal. The CandidateLink and CandidatePage rows state policy only; in
// production neither reaches a classifier.
func TestIsResourceImportantGating(t *testing.T) {
	serves := map[CandidateKind][]Goal{
		CandidateStylesheet: {GoalVisual, GoalStructural},
		CandidateImage:      {GoalVisual},
		CandidateMedia:      {GoalVisual, GoalInteractive},
		CandidateFont:       {GoalVisual},
		CandidateSubtitle:   {GoalTextual},
		CandidateLink:       {GoalStructural},
		CandidateFrame:      {GoalVisual, GoalInteractive},
		CandidateForm:       {GoalInteractive},
		CandidatePage:       {GoalTextual, GoalStructural},
	}
	everyGoal := []Goal{GoalVisual, GoalTextual, GoalInteractive, GoalStructural}

	for kind, served := range serves {
		for _, goal := range everyGoal {
			want := slices.Contains(served, goal)
			goals := GoalSet{goal: true}

			got := IsResourceImportant(FetchCandidate{Kind: kind}, goals)
			if got != want {
				t.Errorf("IsResourceImportant(kind=%s, goal=%s) = %v, want %v",
					kind, goal, got, want)
			}
		}
	}

	// Scripts cannot be judged before parsing, and unknown kinds fail open.
	for _, kind := range []CandidateKind{CandidateScript, CandidateOther} {
		for _, goal := range everyGoal {
			if !IsResourceImportant(FetchCandidate{Kind: kind}, GoalSet{goal: true}) {
				t.Errorf("kind=%s goal=%s: expected unconditional keep", kind, goal)
			}
		}
	}

	// No goals means no goal-based filtering, for every kind.
	for kind := range serves {
		if !IsResourceImportant(FetchCandidate{Kind: kind}, GoalSet{}) {
			t.Errorf("kind=%s with empty goals: want keep", kind)
		}
	}
}
