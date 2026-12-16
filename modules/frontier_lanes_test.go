package modules

import (
	"context"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	"leapfrog/modules/jsengine"
)

func resourceTask(url string, priority bool) CrawlTask {
	return CrawlTask{
		URL:          url,
		ParentURL:    "https://example.com/",
		Kind:         TaskResource,
		ResourceKind: CandidateImage,
		Depth:        1,
		Policy:       testPolicy(),
		Priority:     priority,
	}
}

// nextURL takes the next task, marks it done as a worker would, and returns
// its URL.
func nextURL(t *testing.T, queue *CrawlQueue) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	task, ok := queue.Next(ctx)
	if !ok {
		t.Fatalf("no task available")
	}
	queue.Done()
	return task.URL
}

func TestLaneOf(t *testing.T) {
	script := resourceTask("https://example.com/app.js", false)
	script.JSTicket = &jsengine.ExternalScriptTicket{}
	cases := []struct {
		task CrawlTask
		want lane
	}{
		{script, laneCore},
		{resourceTask("https://example.com/hero.jpg", true), laneCore},
		{pageTask("https://example.com/about", CandidateLink), lanePages},
		{resourceTask("https://example.com/footer.jpg", false), laneRest},
		{speculativeTask("https://example.com/chunk-1.js"), laneSpeculative},
	}
	for _, c := range cases {
		if got := laneOf(c.task); got != c.want {
			t.Errorf("%s: lane %s, want %s", c.task.URL, got, c.want)
		}
	}
}

// speculativeTask is a script URL read from a webpack runtime's text.
func speculativeTask(url string) CrawlTask {
	task := resourceTask(url, false)
	task.ResourceKind = CandidateScript
	task.Source = "js:webpack-chunk"
	return task
}

func TestNextTakesLanesInOrder(t *testing.T) {
	queue := newTestQueue(t)
	queue.Enqueue(speculativeTask("https://example.com/chunk.js"))
	queue.Enqueue(resourceTask("https://example.com/rest.jpg", false))
	queue.Enqueue(pageTask("https://example.com/page", CandidateLink))
	queue.Enqueue(resourceTask("https://example.com/core.jpg", true))

	for _, want := range []string{"https://example.com/core.jpg", "https://example.com/page", "https://example.com/rest.jpg", "https://example.com/chunk.js"} {
		if got := nextURL(t, queue); got != want {
			t.Fatalf("took %s, want %s", got, want)
		}
	}
}

// With RestShare, the rest lane is taken from even while pages are waiting.
func TestRestShareGivesTheRestLaneATurn(t *testing.T) {
	queue := newTestQueue(t)
	queue.RestShare = 0.5
	for i := 0; i < 4; i++ {
		queue.Enqueue(pageTask(fmt.Sprintf("https://example.com/page%d", i), CandidateLink))
	}
	queue.Enqueue(resourceTask("https://example.com/rest.jpg", false))

	var order []string
	for i := 0; i < 5; i++ {
		order = append(order, nextURL(t, queue))
	}
	if order[len(order)-1] == "https://example.com/rest.jpg" {
		t.Fatalf("the rest lane waited for every page: %v", order)
	}
}

// Speculative URLs queued first still wait for a later page's stylesheets
// and images, yet SpeculativeShare gives them a turn while other work waits.
func TestSpeculativeLaneYieldsToPageResourcesButProgresses(t *testing.T) {
	queue := newTestQueue(t)
	queue.SpeculativeShare = 0.25
	for i := 0; i < 6; i++ {
		queue.Enqueue(speculativeTask(fmt.Sprintf("https://example.com/chunk-%d.js", i)))
	}
	for i := 0; i < 6; i++ {
		queue.Enqueue(resourceTask(fmt.Sprintf("https://example.com/style-%d.css", i), false))
	}
	var order []string
	for i := 0; i < 12; i++ {
		order = append(order, nextURL(t, queue))
	}
	firstChunk := -1
	for i, u := range order {
		if strings.Contains(u, "chunk-") {
			firstChunk = i
			break
		}
	}
	if firstChunk < 1 || firstChunk >= 6 {
		t.Fatalf("want the first speculative URL after some page resources but before all of them: %v", order)
	}
}

func TestSpeculativeURLsTakeNoPrioritySlot(t *testing.T) {
	queue := newTestQueue(t)
	left := 3
	enqueueJSDiscoveredURL(jsengine.DiscoveredURL{URL: "https://cdn.example.com/chunk-9.js", API: "webpack-chunk"},
		"https://example.com/", 1, queue, testPolicy(), &left)
	if left != 3 {
		t.Fatalf("a webpack chunk used a priority slot: %d left", left)
	}
	if got := queue.queuedByLane[laneSpeculative].Load(); got != 1 {
		t.Fatalf("speculative lane queued %d, want 1", got)
	}
}

func TestNextWaitsForWorkAndStopsOnceClosed(t *testing.T) {
	queue := newTestQueue(t)

	enqueued := make(chan struct{})
	go func() {
		defer close(enqueued)
		time.Sleep(50 * time.Millisecond)
		queue.Enqueue(resourceTask("https://example.com/late.jpg", false))
	}()
	if got := nextURL(t, queue); got != "https://example.com/late.jpg" {
		t.Fatalf("took %s", got)
	}
	<-enqueued // let Enqueue finish: it logs after handing the task over

	closed := make(chan struct{})
	go func() {
		queue.WaitAndClose()
		close(closed)
	}()
	<-closed
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if _, ok := queue.Next(ctx); ok {
		t.Fatalf("Next returned a task from a closed queue")
	}
	if ctx.Err() != nil {
		t.Fatalf("Next waited on a closed queue instead of returning")
	}
}

// A lane that has backed up into its overflow does not hold up the others: a
// page's first resources still go first.
func TestOverflowIsPerLane(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	queue := NewCrawlQueue(ctx, 1) // per lane: one buffered, one in overflow

	for i := 0; i < 2; i++ {
		if !queue.Enqueue(resourceTask(fmt.Sprintf("https://example.com/rest%d.jpg", i), false)) {
			t.Fatalf("rest task %d was dropped", i)
		}
	}
	if queue.Enqueue(resourceTask("https://example.com/rest2.jpg", false)) {
		t.Fatalf("a full lane and overflow should drop, as before")
	}
	queue.Enqueue(resourceTask("https://example.com/core.jpg", true))
	if got := nextURL(t, queue); got != "https://example.com/core.jpg" {
		t.Fatalf("a full rest lane held up the core lane: took %s", got)
	}
	for _, want := range []string{"https://example.com/rest0.jpg", "https://example.com/rest1.jpg"} {
		if got := nextURL(t, queue); got != want {
			t.Fatalf("took %s, want %s (overflow order)", got, want)
		}
	}

	// The flusher logs a move under the queue's lock, after handing the task
	// over; let that finish before the next test swaps Stdout.
	queue.mu.Lock()
	queue.mu.Unlock()
}

// The tests above leave Stdout alone: the queue's own goroutines log through
// it, so swapping it while a queue is live is not safe. Tests below that swap
// it do so before creating their queue.

// A crawled page's first PageCoreResources resources -- not counting video or
// audio -- go in the core lane, and the rest behind pages.
func TestCrawlSeedPutsAPagesFirstResourcesFirst(t *testing.T) {
	original := Stdout
	Stdout = io.Discard
	t.Cleanup(func() { Stdout = original })
	queue := newTestQueue(t)

	var body strings.Builder
	body.WriteString(`<video src="/clip.mp4"></video>`)
	for i := 0; i < 12; i++ {
		fmt.Fprintf(&body, `<img src="/img%02d.jpg">`, i)
	}
	html := "<html><head></head><body>" + body.String() + "</body></html>"
	// Depth 1: a seed's own page (depth 0) gets SeedPageCoreResources slots.
	if err := CrawlSeed("https://example.com/", html, nil, 1, queue, testPolicy(), nil, nil); err != nil {
		t.Fatalf("CrawlSeed: %v", err)
	}

	priority := map[string]bool{}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	for len(priority) < 13 {
		task, ok := queue.Next(ctx)
		if !ok {
			t.Fatalf("expected 13 resources, got %d: %v", len(priority), priority)
		}
		priority[task.URL] = task.Priority
		queue.Done()
	}

	if priority["https://example.com/clip.mp4"] {
		t.Fatalf("a video counted as one of the page's first resources")
	}
	for i := 0; i < 12; i++ {
		url := fmt.Sprintf("https://example.com/img%02d.jpg", i)
		if want := i < 10; priority[url] != want {
			t.Fatalf("%s priority=%v, want %v", url, priority[url], want)
		}
	}
}

// URLs the regex fallback scrapes from a failed script are fetched only if
// they look like subresources; page-like ones are dropped.
func TestStaticScanKeepsOnlySubresources(t *testing.T) {
	for url, want := range map[string]FetchDecision{
		"https://cdn.example.com/app.js":                   DecisionFetchResource,
		"https://cdn.example.com/site.css":                 DecisionFetchResource,
		"https://cdn.example.com/hero.webp":                DecisionFetchResource,
		"https://cdn.example.com/font.woff2":               DecisionFetchResource,
		"https://cdn.example.com/clip.mp4":                 DecisionFetchResource,
		"https://www.example.com/madrid/2026/10/21/a.html": DecisionSkip,
		"https://www.example.com/news/":                    DecisionSkip,
		"https://api.example.com/v1/config":                DecisionSkip,
	} {
		if got := DecideJSFetch("static-scan", url); got != want {
			t.Errorf("%s: %v, want %v", url, got, want)
		}
	}
	if got := DecideJSFetch("fetch", "https://api.example.com/v1/config"); got != DecisionFetchResource {
		t.Errorf("a URL a running script actually fetched is still fetched: %v", got)
	}
}

// With every lane backed up, the rest and speculative lanes each go first on
// their own share of picks; neither takes the other's turns.
func TestRestAndSpeculativeLanesEachGetTheirShare(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	const picks = 400
	queue := NewCrawlQueue(ctx, 4*picks)
	queue.RestShare = 0.1
	queue.SpeculativeShare = 0.05
	for i := 0; i < picks; i++ {
		queue.Enqueue(resourceTask(fmt.Sprintf("https://example.com/core-%d.png", i), true))
		queue.Enqueue(resourceTask(fmt.Sprintf("https://example.com/rest-%d.png", i), false))
		queue.Enqueue(speculativeTask(fmt.Sprintf("https://example.com/chunk-%d.js", i)))
	}
	rest, speculative := 0, 0
	for i := 0; i < picks; i++ {
		u := nextURL(t, queue)
		switch {
		case strings.Contains(u, "rest-"):
			rest++
		case strings.Contains(u, "chunk-"):
			speculative++
		}
	}
	if rest != picks/10 || speculative != picks/20 {
		t.Fatalf("rest went first %d times and speculative %d in %d picks, want %d and %d",
			rest, speculative, picks, picks/10, picks/20)
	}
}

// A seed's own page puts all its resources in the first lane; a later page
// only its first PageCoreResources.
func TestSeedPagesGetAllTheirResourcesFirst(t *testing.T) {
	images := func(page string, n int) []FetchCandidate {
		var out []FetchCandidate
		for i := 0; i < n; i++ {
			out = append(out, FetchCandidate{URL: fmt.Sprintf("%simg-%d.png", page, i), Kind: CandidateImage, Source: "img[src]", InitiatorURL: page})
		}
		return out
	}
	for _, tc := range []struct {
		depth    int
		wantCore int64
	}{{0, 50}, {1, int64(PageCoreResources)}} {
		ctx, cancel := context.WithCancel(context.Background())
		queue := NewCrawlQueue(ctx, 200)
		page := fmt.Sprintf("https://example.com/depth-%d/", tc.depth)
		routePageCandidates(page, images(page, 50), tc.depth, queue, testPolicy(), nil, coreResourcesFor(tc.depth))
		if got := queue.queuedByLane[laneCore].Load(); got != tc.wantCore {
			t.Errorf("depth %d: %d resources in the first lane, want %d", tc.depth, got, tc.wantCore)
		}
		cancel()
	}
}
