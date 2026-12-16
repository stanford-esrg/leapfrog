package modules

import (
	"strings"
	"testing"
)

// Ad/tracker blocking must apply even without --enable-prefetch-filtering.
func TestShouldFetchResourceAdblockBeatsPrefetchToggle(t *testing.T) {
	withFilterToggles(t, false, true)

	candidate := FetchCandidate{
		URL:          "https://securepubads.g.doubleclick.net/gampad/ads",
		Kind:         CandidateScript,
		InitiatorURL: "https://example.com/",
	}

	keep, reason := ShouldFetchResource(candidate, GoalSet{})
	if keep {
		t.Fatal("a third-party ad must be dropped with prefetch filtering off")
	}
	if !strings.HasPrefix(reason, "ad-or-tracker:") {
		t.Errorf("reason = %q, want an ad-or-tracker: rule", reason)
	}
}

// CandidatePage is the sentinel meaning "ad-check only": page tasks are how
// the crawl reaches further pages, so they must not be goal-filtered.
func TestShouldFetchResourcePageKindSkipsGoalFilter(t *testing.T) {
	withFilterToggles(t, true, false)

	candidate := FetchCandidate{
		URL:          "https://example.com/section",
		Kind:         CandidatePage,
		InitiatorURL: "https://example.com/",
	}

	if keep, reason := ShouldFetchResource(candidate, GoalSet{GoalVisual: true}); !keep {
		t.Errorf("page kind was goal-filtered (%s); the frontier must not be", reason)
	}
}

// An empty kind (from JS discovery) is inferred from the URL; an extensionless
// URL becomes CandidateOther, which is always kept.
func TestShouldFetchResourceInfersEmptyKind(t *testing.T) {
	withFilterToggles(t, true, false)

	textualOnly := GoalSet{GoalTextual: true}

	if keep, _ := ShouldFetchResource(
		FetchCandidate{URL: "https://cdn.example.com/hero.jpg"}, textualOnly,
	); keep {
		t.Error("an inferred image kind should be dropped for a textual-only crawl")
	}

	if keep, _ := ShouldFetchResource(
		FetchCandidate{URL: "https://api.example.com/v1/items"}, textualOnly,
	); !keep {
		t.Error("an extensionless URL infers CandidateOther and must be kept")
	}
}

// No goals means nothing to weigh a candidate against, matching FilterPostparse.
func TestShouldFetchResourceEmptyGoalsKeepsEverything(t *testing.T) {
	withFilterToggles(t, true, false)

	candidate := FetchCandidate{
		URL:          "https://cdn.example.com/hero.jpg",
		Kind:         CandidateImage,
		InitiatorURL: "https://example.com/",
	}

	if keep, reason := ShouldFetchResource(candidate, GoalSet{}); !keep {
		t.Errorf("an empty goal set must filter nothing, got %s", reason)
	}
}

// The drop reason must name the kind that was judged.
func TestShouldFetchResourceReasonNamesTheKind(t *testing.T) {
	withFilterToggles(t, true, false)

	candidate := FetchCandidate{
		URL:          "https://cdn.example.com/hero.jpg",
		Kind:         CandidateImage,
		InitiatorURL: "https://example.com/",
	}

	keep, reason := ShouldFetchResource(candidate, GoalSet{GoalTextual: true})
	if keep {
		t.Fatal("expected an image to be dropped for a textual-only crawl")
	}
	if want := "kind=image serves no active goal"; reason != want {
		t.Errorf("reason = %q, want %q", reason, want)
	}
}

// DecideFetch is an early exit for the same policy, so it must agree with
// Enqueue's verdict rather than drift from it.
func TestDecideFetchAgreesWithTheGate(t *testing.T) {
	withFilterToggles(t, true, false)

	textualOnly := GoalSet{GoalTextual: true}

	cases := []struct {
		kind CandidateKind
		want FetchDecision
	}{
		{CandidateLink, DecisionCrawlPage},         // links are never goal-filtered
		{CandidateFrame, DecisionSkip},             // visual||interactive
		{CandidateForm, DecisionSkip},              // interactive
		{CandidateImage, DecisionSkip},             // visual
		{CandidateSubtitle, DecisionFetchResource}, // textual
		{CandidateScript, DecisionFetchResource},   // never dropped pre-fetch
	}

	for _, c := range cases {
		candidate := FetchCandidate{
			URL:          "https://example.com/asset",
			Kind:         c.kind,
			InitiatorURL: "https://example.com/",
		}
		if got, reason := DecideFetch(candidate, textualOnly); got != c.want {
			t.Errorf("DecideFetch(%s) = %s (%s), want %s", c.kind, got, reason, c.want)
		}
	}
}
