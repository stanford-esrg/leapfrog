package modules

import (
	"context"
	"fmt"
	"leapfrog/modules/jsengine"
	"math"
	"sync"
	"sync/atomic"
	"time"
)

// CrawlTaskKind says how a task's response is handled: a page is parsed for
// links and runs its scripts, a resource (script, stylesheet, image, ...) is
// archived and, for CSS and JS, scanned for further resources.
type CrawlTaskKind string

const (
	TaskPage     CrawlTaskKind = "page"
	TaskResource CrawlTaskKind = "resource"
)

// CrawlTask is one URL waiting in the frontier to be fetched.
type CrawlTask struct {
	URL string

	// ParentURL is the page that referenced URL; it is sent as the Referer
	// and is the initiator for first- versus third-party checks.
	ParentURL string

	Kind         CrawlTaskKind
	ResourceKind CandidateKind

	// Depth is the number of link hops from the seed; a page's resources
	// share the page's depth.
	Depth int

	// Policy is the scope and goals of the seed this task descends from.
	Policy CrawlPolicy

	// JSTicket is set on a script that a page's JS session is waiting for.
	// The worker must complete it exactly once, whatever the fetch's outcome
	// (see jsengine.ExternalScriptTicket).
	JSTicket *jsengine.ExternalScriptTicket

	// DiscoveredKind is the CandidateKind that produced this task, unlike
	// ResourceKind, which is how to fetch it (always CandidatePage for pages).
	// Only Enqueue's goal filter reads it; an unset kind is not filtered.
	DiscoveredKind CandidateKind

	// Source is the candidate's discovery tag ("a[href]", "text-scan", ...),
	// so Enqueue can rebuild the FetchCandidate.
	Source string

	// ScriptArchive owns the script's archival decision (whether its WARC
	// record is kept), which depends on what the script does when its page
	// runs it. Nil for non-scripts or when post-parse filtering is off.
	ScriptArchive *ScriptArchiveRegistry

	// IsMediaCandidate marks an <iframe> src (a TaskPage) or
	// <video>/<audio>/<source> src (a TaskResource) to probe with a
	// MediaDownloader before the normal fetch path.
	IsMediaCandidate bool

	// Priority puts a task in laneCore; set on a page's first resources and
	// frames so they are captured with the page.
	Priority bool
}

// lane is a priority class in the frontier (the crawl's queue of URLs still
// to fetch; see CrawlQueue). Workers take from the first non-empty lane, in
// order:
//
//   - laneCore: scripts a JS session is waiting on (tasks with a ticket) and
//     each page's first few resources (Priority);
//   - lanePages: pages;
//   - laneRest: every other resource;
//   - laneSpeculative: URLs read from a script's text rather than requested
//     by a page (see isSpeculativeSource), which can run to thousands per
//     page (every chunk a webpack runtime names).
//
// This keeps a page's resources from queueing behind every waiting page, and
// any page's stylesheets and images from queueing behind speculative URLs.
// CrawlQueue.RestShare and SpeculativeShare keep the later lanes from
// starving.
type lane int

const (
	laneCore lane = iota
	lanePages
	laneRest
	laneSpeculative
	laneCount
)

func (l lane) String() string {
	return [...]string{"core", "pages", "rest", "speculative"}[l]
}

// isSpeculativeSource reports whether a task's Source marks a URL read from
// a script's text (jsengine's "static-scan" and "webpack-chunk" labels).
func isSpeculativeSource(source string) bool {
	return source == "js:static-scan" || source == "js:webpack-chunk"
}

func laneOf(task CrawlTask) lane {
	switch {
	case task.JSTicket != nil || task.Priority:
		return laneCore
	case task.Kind == TaskPage:
		return lanePages
	case isSpeculativeSource(task.Source):
		return laneSpeculative
	default:
		return laneRest
	}
}

// overflowFlushInterval is how often the flusher retries moving overflowed
// tasks into their lanes.
const overflowFlushInterval = 250 * time.Millisecond

// CrawlQueue is the crawl's frontier: the queue of tasks still to fetch,
// shared by all workers. It deduplicates URLs, applies the pre-fetch filter
// (see Enqueue) and splits tasks into priority lanes. Its WaitGroup counts
// queued and in-progress tasks plus Holds, and the crawl ends once it reaches
// zero (see WaitAndClose).
type CrawlQueue struct {
	// lanes holds the queued tasks of each lane (see lane).
	lanes [laneCount]chan CrawlTask

	// seen holds the frontierKey of every URL queued, claimed or marked seen,
	// so each is fetched at most once per task kind. Guarded by mu.
	seen map[string]bool

	mu sync.Mutex
	wg sync.WaitGroup

	ctx context.Context

	// overflow is, per lane, a FIFO of tasks that did not fit in the lane.
	// Guarded by mu. Each entry still holds its wg.Add(1) from Enqueue.
	overflow    [laneCount][]CrawlTask
	overflowCap int

	// RestShare is the fraction of picks that try laneRest first; 0 takes
	// from it only when the other lanes are empty. Set before workers start.
	RestShare float64

	// SpeculativeShare is the same for laneSpeculative.
	SpeculativeShare float64

	// picks numbers Next's calls, to time the lane-share turns. The per-lane
	// counters feed LaneSummary and Progress.
	picks        atomic.Int64
	queuedByLane [laneCount]atomic.Int64
	takenByLane  [laneCount]atomic.Int64
}

// NewCrawlQueue returns an empty queue whose lanes and overflow each hold up
// to bufferSize tasks (1000 if bufferSize <= 0). ctx is the crawl's lifetime;
// its end stops the overflow flusher and further Enqueues.
func NewCrawlQueue(ctx context.Context, bufferSize int) *CrawlQueue {
	if bufferSize <= 0 {
		bufferSize = 1000
	}

	q := &CrawlQueue{
		seen:        make(map[string]bool),
		ctx:         ctx,
		overflowCap: bufferSize,
	}
	for l := range q.lanes {
		q.lanes[l] = make(chan CrawlTask, bufferSize)
	}

	go q.flushOverflow()

	return q
}

// goalFilterKind is the kind Enqueue presents to ShouldFetchResource.
//
// Resources keep their own kind. Of page tasks only frames and forms do: the
// crawl does not rely on them to expand, so goal filtering may drop them.
// Every other page task is presented as CandidatePage, which is never
// goal-filtered, or a visual- or interactive-only crawl would stop at its
// seeds. Listing the filterable kinds rather than the unfilterable ones
// matters: a JS-discovered page has no kind, and IsResourceImportant rejects
// kinds without a classifier, so passing kinds through by default would
// stall the frontier.
func goalFilterKind(task CrawlTask) CandidateKind {
	if task.Kind == TaskResource {
		return task.ResourceKind
	}

	switch task.DiscoveredKind {
	case CandidateFrame, CandidateForm:
		return task.DiscoveredKind
	default:
		return CandidatePage
	}
}

// Next returns the next task from the first non-empty lane, or false once the
// queue has closed or ctx is done. Every 1/RestShare-th pick tries laneRest
// first, and every 1/SpeculativeShare-th laneSpeculative.
func (q *CrawlQueue) Next(ctx context.Context) (CrawlTask, bool) {
	order := [laneCount]lane{laneCore, lanePages, laneRest, laneSpeculative}
	pick := q.picks.Add(1)
	// The speculative lane's turns are offset by one pick so they don't land
	// on the rest lane's: with shares of 1/10 and 1/20, every speculative
	// turn would otherwise also be a rest turn, and the rest lane, checked
	// first, would take it.
	switch {
	case turn(pick, q.RestShare):
		order = [laneCount]lane{laneRest, laneCore, lanePages, laneSpeculative}
	case turn(pick+1, q.SpeculativeShare):
		order = [laneCount]lane{laneSpeculative, laneCore, lanePages, laneRest}
	}
	for _, l := range order {
		select {
		case task, ok := <-q.lanes[l]:
			if ok {
				q.takenByLane[l].Add(1)
				return task, true
			}
		default:
		}
	}

	// Nothing queued: take whatever arrives first. A closed lane is set to
	// nil, which a select never chooses.
	waiting := q.lanes
	for waiting[laneCore] != nil || waiting[lanePages] != nil || waiting[laneRest] != nil || waiting[laneSpeculative] != nil {
		var (
			task CrawlTask
			ok   bool
			from lane
		)
		select {
		case <-ctx.Done():
			return CrawlTask{}, false
		case task, ok = <-waiting[laneCore]:
			from = laneCore
		case task, ok = <-waiting[lanePages]:
			from = lanePages
		case task, ok = <-waiting[laneRest]:
			from = laneRest
		case task, ok = <-waiting[laneSpeculative]:
			from = laneSpeculative
		}
		if !ok {
			waiting[from] = nil
			continue
		}
		q.takenByLane[from].Add(1)
		return task, true
	}
	return CrawlTask{}, false
}

// turn reports whether pick is one of the share of picks a lane goes first
// on; a share <= 0 never does.
func turn(pick int64, share float64) bool {
	if share <= 0 {
		return false
	}
	every := int64(math.Max(1, math.Round(1/share)))
	return pick%every == 0
}

// LaneSummary reports, per lane, how many tasks were queued and taken.
func (q *CrawlQueue) LaneSummary() string {
	out := ""
	for l := lane(0); l < laneCount; l++ {
		out += fmt.Sprintf(" %s: queued=%d taken=%d", l, q.queuedByLane[l].Load(), q.takenByLane[l].Load())
	}
	return out[1:]
}

// Progress reports how many page and resource tasks workers have taken so
// far, and how many queued tasks are still waiting.
func (q *CrawlQueue) Progress() (pages, resources, waiting int64) {
	for l := lane(0); l < laneCount; l++ {
		taken := q.takenByLane[l].Load()
		waiting += q.queuedByLane[l].Load() - taken
		if l == lanePages {
			pages += taken
		} else {
			resources += taken
		}
	}
	return pages, resources, waiting
}

// Context is the crawl's lifetime: done once the time limit is reached or the
// crawl is cancelled.
func (q *CrawlQueue) Context() context.Context {
	return q.ctx
}

// Enqueue adds task to the frontier and reports whether it was queued. It
// canonicalizes the URL and drops the task if the crawl has ended, the URL
// is a duplicate, a page is past its seed's hop limit, the pre-fetch filter
// rejects it, or its lane and overflow are both full.
func (q *CrawlQueue) Enqueue(task CrawlTask) bool {
	if q.ctx.Err() != nil {
		return false
	}
	if task.URL == "" {
		return false
	}
	key, canonicalURL, ok := frontierKey(task.Kind, task.URL)
	if !ok {
		return false
	}
	task.URL = canonicalURL

	if task.Kind == TaskPage {
		if task.Depth > task.Policy.MaxHops {
			return false
		}
	}

	// Every queued discovery path passes here, so the filter cannot be
	// bypassed. It runs before the seen mark, so a drop is per discovery: the
	// same URL rediscovered via another path can still be queued. The one
	// path that never enqueues, a page script's fetch()/XHR (FetchResource in
	// processPageJavaScript), applies the filter itself.
	candidate := FetchCandidate{
		URL:          task.URL,
		Kind:         goalFilterKind(task),
		Source:       task.Source,
		InitiatorURL: task.ParentURL,
		Depth:        task.Depth,
	}
	if keep, reason := ShouldFetchResource(candidate, task.Policy.Goals); !keep {
		fmt.Fprintf(Stdout, "prefetch-filtered kind=%s reason=%s url=%s\n",
			candidate.Kind, reason, task.URL)
		return false
	}

	q.mu.Lock()
	if q.seen[key] {
		q.mu.Unlock()
		return false
	}

	q.seen[key] = true
	q.wg.Add(1)
	q.mu.Unlock()

	into := laneOf(task)
	select {
	case q.lanes[into] <- task:
		q.queuedByLane[into].Add(1)
		fmt.Fprintf(Stdout, "queued kind=%s depth=%d url=%s\n", task.Kind, task.Depth, task.URL)
		return true

	default:
		// Lane full: defer to overflow, keeping the seen mark and wg.Add.
		q.mu.Lock()
		if len(q.overflow[into]) < q.overflowCap {
			q.overflow[into] = append(q.overflow[into], task)
			n := len(q.overflow[into])
			q.queuedByLane[into].Add(1)
			q.mu.Unlock()

			fmt.Fprintf(Stdout, "queue full, deferred kind=%s depth=%d url=%s overflow=%d\n", task.Kind, task.Depth, task.URL, n)
			return true
		}

		// Overflow full too: drop, undoing wg.Add or WaitAndClose hangs.
		delete(q.seen, key)
		q.mu.Unlock()

		q.wg.Done()

		fmt.Fprintf(Stdout, "queue and overflow full, dropping kind=%s depth=%d url=%s\n", task.Kind, task.Depth, task.URL)
		return false
	}
}

// Done marks one task, taken from Next, as finished, or releases a Hold.
func (q *CrawlQueue) Done() {
	q.wg.Done()
}

// Hold keeps the crawl from finishing while non-task work is pending (e.g. a
// page waiting on a cached script). Pair each successful Hold with Done. It
// returns false, holding nothing, once the crawl is cancelled. Call it only
// while the caller's task still holds the queue open, so the WaitGroup is
// never raised from zero.
func (q *CrawlQueue) Hold() bool {
	if q.ctx.Err() != nil {
		return false
	}
	q.wg.Add(1)
	return true
}

// flushOverflow periodically moves overflowed tasks into their lanes until
// ctx is done.
func (q *CrawlQueue) flushOverflow() {
	ticker := time.NewTicker(overflowFlushInterval)
	defer ticker.Stop()

	for {
		select {
		case <-q.ctx.Done():
			return
		case <-ticker.C:
			q.drainOverflowOnce()
		}
	}
}

// drainOverflowOnce moves as many overflowed tasks into their lanes as fit,
// preserving FIFO order.
func (q *CrawlQueue) drainOverflowOnce() {
	q.mu.Lock()
	defer q.mu.Unlock()

	for l := range q.overflow {
		backlog := q.overflow[l]
		moved := 0
	flush:
		for moved < len(backlog) {
			select {
			case q.lanes[l] <- backlog[moved]:
				moved++
			default:
				break flush
			}
		}

		if moved == 0 {
			continue
		}

		remaining := len(backlog) - moved
		copy(backlog, backlog[moved:])
		backlog = backlog[:remaining]
		if remaining == 0 {
			backlog = nil
		}
		q.overflow[l] = backlog

		fmt.Fprintf(Stdout, "overflow flush lane=%s moved=%d remaining=%d\n", lane(l), moved, remaining)
	}
}

// WaitAndClose blocks until every queued task and Hold is done, then closes
// the lanes so Next returns false and the workers exit. If the crawl's
// context ends first, it returns without closing them.
func (q *CrawlQueue) WaitAndClose() {
	done := make(chan struct{})
	go func() {
		q.wg.Wait()
		close(done)
	}()

	select {
	case <-done:
		for _, tasks := range q.lanes {
			close(tasks)
		}
	case <-q.ctx.Done():
		// Lanes stay open: Enqueue callers may still send on them, and the
		// process exits soon after.
	}
}

// frontierKey returns the seen-map key for rawURL as a task of kind, and the
// canonical URL it is built from. The kind prefix means the same URL can be
// queued once as a page and once as a resource.
func frontierKey(kind CrawlTaskKind, rawURL string) (string, string, bool) {
	canonical, ok := CanonicalizeURL(rawURL)
	if !ok {
		return "", "", false
	}
	return string(kind) + "|" + canonical, canonical, true
}

// ClaimPage marks rawURL seen as a page and reports whether it was unseen, so
// of two fetches redirected to the same page only the first fetches it.
func (q *CrawlQueue) ClaimPage(rawURL string) bool {
	key, _, ok := frontierKey(TaskPage, rawURL)
	if !ok {
		return true
	}

	q.mu.Lock()
	defer q.mu.Unlock()
	if q.seen[key] {
		return false
	}
	q.seen[key] = true
	return true
}

// MarkSeen records task's URL as seen without queueing it, e.g. the target
// and hops of a fetch that was redirected, so later links to them are not
// fetched again.
func (q *CrawlQueue) MarkSeen(task CrawlTask) {
	key, _, ok := frontierKey(task.Kind, task.URL)
	if !ok {
		return
	}

	q.mu.Lock()
	q.seen[key] = true
	q.mu.Unlock()
}
