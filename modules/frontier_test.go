package modules

import (
	"bytes"
	"context"
	"io"
	"strings"
	"testing"
)

// withFilterToggles sets the package-level filter toggles for one test.
// Tests that use it drive Enqueue's filter gate, so none may run in parallel.
func withFilterToggles(t *testing.T, prefetch bool, adblock bool) {
	t.Helper()

	originalPrefetch, originalAdblock := PrefetchFilteringEnabled, AdblockEnabled
	PrefetchFilteringEnabled, AdblockEnabled = prefetch, adblock
	t.Cleanup(func() {
		PrefetchFilteringEnabled, AdblockEnabled = originalPrefetch, originalAdblock
	})
}

// captureStdout redirects the package logger for the duration of a test.
func captureStdout(t *testing.T) *bytes.Buffer {
	t.Helper()

	buf := &bytes.Buffer{}
	original := Stdout
	Stdout = buf
	t.Cleanup(func() { Stdout = original })

	return buf
}

// newTestQueue builds a queue whose flusher goroutine stops with the test.
func newTestQueue(t *testing.T) *CrawlQueue {
	t.Helper()

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	return NewCrawlQueue(ctx, 64)
}

// testPolicy is an example.com seed's policy: two hops, the given goals.
func testPolicy(goals ...Goal) CrawlPolicy {
	set := GoalSet{}
	for _, goal := range goals {
		set[goal] = true
	}

	return BuildCrawlPolicy("https://example.com/", ScopeConfig{}, 2, set)
}

// pageTask is a depth-1 page task found on the seed as a candidate of kind
// discovered.
func pageTask(url string, discovered CandidateKind, goals ...Goal) CrawlTask {
	return CrawlTask{
		URL:            url,
		ParentURL:      "https://example.com/",
		Kind:           TaskPage,
		ResourceKind:   CandidatePage,
		DiscoveredKind: discovered,
		Depth:          1,
		Policy:         testPolicy(goals...),
	}
}

func TestEnqueueDropsFrameAndFormByGoals(t *testing.T) {
	cases := []struct {
		name       string
		discovered CandidateKind
		goals      []Goal
		wantQueued bool
	}{
		// classifyFrameImportance is visual||interactive.
		{"frame dropped for textual only", CandidateFrame, []Goal{GoalTextual}, false},
		{"frame kept for visual", CandidateFrame, []Goal{GoalVisual}, true},
		{"frame kept for interactive", CandidateFrame, []Goal{GoalInteractive}, true},

		// classifyFormImportance is interactive.
		{"form dropped for textual only", CandidateForm, []Goal{GoalTextual}, false},
		{"form dropped for visual only", CandidateForm, []Goal{GoalVisual}, false},
		{"form kept for interactive", CandidateForm, []Goal{GoalInteractive}, true},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			withFilterToggles(t, true, false)
			captureStdout(t)

			queue := newTestQueue(t)
			got := queue.Enqueue(pageTask("https://example.com/embed", c.discovered, c.goals...))

			if got != c.wantQueued {
				t.Errorf("Enqueue(%s, goals=%v) = %v, want %v",
					c.discovered, c.goals, got, c.wantQueued)
			}
		})
	}
}

// Links and pages must never be goal-filtered, or a visual- or
// interactive-only crawl would never leave its seeds. This is why
// goalFilterKind's allowlist is positive rather than "all but link".
func TestEnqueueNeverDropsLinkOrPageTasks(t *testing.T) {
	kinds := []CandidateKind{CandidateLink, CandidatePage, ""}
	goalSets := [][]Goal{
		{GoalTextual}, {GoalVisual}, {GoalStructural}, {GoalInteractive},
	}

	for _, kind := range kinds {
		for _, goals := range goalSets {
			withFilterToggles(t, true, false)
			captureStdout(t)

			queue := newTestQueue(t)
			if !queue.Enqueue(pageTask("https://example.com/section", kind, goals...)) {
				t.Fatalf("page task with DiscoveredKind=%q was dropped for goals=%v; "+
					"the crawl frontier must expand under every goal set, or a run "+
					"archives its seed pages only", kind, goals)
			}
		}
	}
}

// The drop is per-discovery, not per-URL: Enqueue returns before touching the
// seen map. frontierKey namespaces only by CrawlTaskKind, so marking a dropped
// frame seen would also suppress the same URL arriving as a link.
func TestEnqueueFrameDropIsNotMarkedSeen(t *testing.T) {
	withFilterToggles(t, true, false)
	captureStdout(t)

	queue := newTestQueue(t)
	const url = "https://example.com/widget"

	if queue.Enqueue(pageTask(url, CandidateFrame, GoalTextual)) {
		t.Fatal("expected the frame task to be dropped for a textual-only goal set")
	}
	if !queue.Enqueue(pageTask(url, CandidateLink, GoalTextual)) {
		t.Error("the same URL rediscovered as a link must still enter the frontier")
	}
}

func TestPrefetchFilteringDisabledKeepsFramesAndForms(t *testing.T) {
	withFilterToggles(t, false, false)
	captureStdout(t)

	queue := newTestQueue(t)
	for _, kind := range []CandidateKind{CandidateFrame, CandidateForm} {
		if !queue.Enqueue(pageTask("https://example.com/"+string(kind), kind, GoalTextual)) {
			t.Errorf("%s must be enqueued when prefetch filtering is off", kind)
		}
	}
}

// A drop is recorded nowhere but the crawl log, so the line has to carry both
// the kind and the rule that fired.
func TestEnqueueLogsDropReason(t *testing.T) {
	t.Run("goal drop", func(t *testing.T) {
		withFilterToggles(t, true, false)
		buf := captureStdout(t)

		queue := newTestQueue(t)
		queue.Enqueue(pageTask("https://example.com/embed", CandidateFrame, GoalTextual))

		if got := buf.String(); !strings.Contains(got, "prefetch-filtered kind=frame reason=") {
			t.Errorf("missing an auditable drop line, got %q", got)
		}
	})

	t.Run("ad drop", func(t *testing.T) {
		withFilterToggles(t, false, true)
		buf := captureStdout(t)

		queue := newTestQueue(t)
		task := CrawlTask{
			URL:          "https://securepubads.g.doubleclick.net/gampad/ads",
			ParentURL:    "https://example.com/",
			Kind:         TaskResource,
			ResourceKind: CandidateScript,
			Depth:        1,
			Policy:       testPolicy(GoalTextual),
		}
		if queue.Enqueue(task) {
			t.Fatal("a third-party ad script must not be enqueued")
		}
		if got := buf.String(); !strings.Contains(got, "reason=ad-or-tracker") {
			t.Errorf("expected reason=ad-or-tracker, got %q", got)
		}
	})
}

// Adblock must work whether or not goal filtering is enabled.
func TestEnqueueAdblockIndependentOfPrefetchToggle(t *testing.T) {
	withFilterToggles(t, false, true)
	captureStdout(t)

	queue := newTestQueue(t)
	task := CrawlTask{
		URL:          "https://securepubads.g.doubleclick.net/gampad/ads",
		ParentURL:    "https://example.com/",
		Kind:         TaskResource,
		ResourceKind: CandidateScript,
		Depth:        1,
		Policy:       testPolicy(),
	}

	if queue.Enqueue(task) {
		t.Error("ads must be blocked with PrefetchFilteringEnabled off")
	}
}

// Enqueue passes task.ParentURL as the initiator, which lets the ad rule tell
// a publisher's own path from a third-party beacon.
func TestEnqueuePassesInitiatorToAdblock(t *testing.T) {
	withFilterToggles(t, false, true)
	captureStdout(t)

	queue := newTestQueue(t)
	task := CrawlTask{
		URL:          "https://shop.example.com/collections/shoes",
		ParentURL:    "https://www.example.com/",
		Kind:         TaskPage,
		ResourceKind: CandidatePage,
		Depth:        1,
		Policy:       testPolicy(),
	}

	if !queue.Enqueue(task) {
		t.Error("a first-party /collections path must not be dropped as a tracker")
	}
}

var _ io.Writer = (*bytes.Buffer)(nil)
