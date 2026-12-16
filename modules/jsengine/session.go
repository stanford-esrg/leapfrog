package jsengine

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/dop251/goja"
	"github.com/dop251/goja/parser"
)

// maxCallStackSize is about where browsers overflow for ordinary frames.
const maxCallStackSize = 10_000

// Interrupt values, distinguishing a script that ran out its own budget from
// one cut off by the crawl ending.
const (
	interruptScriptTimeout = "JavaScript timeout"
	interruptCrawlDeadline = "crawl deadline"
)

// Errors for registering or completing a script at the wrong time:
// ErrSessionSealed after Seal, ErrSessionClosed once the session has finished
// or given up on its tickets, and ErrTicketAlreadyComplete for a second
// Complete on one ticket.
var (
	ErrSessionSealed         = errors.New("page JavaScript session is sealed")
	ErrSessionClosed         = errors.New("page JavaScript session is closed")
	ErrTicketAlreadyComplete = errors.New("external script ticket is already complete")
)

// scriptExecution hands a script from a crawl worker to the owner goroutine,
// which reports cause (the fetch error) if set, otherwise runs the script if
// execute is set, and sends the outcome on ack.
type scriptExecution struct {
	script  Script
	execute bool
	cause   error
	ack     chan error
	// position is -1 for dynamically injected scripts, otherwise the
	// document-order index; it selects the timeout budget.
	position int
	// requestedURL is the URL the page asked for (script.ScriptURL may be a
	// crawler rewrite); the page's script elements are keyed by it.
	requestedURL string
}

// classifiedScript is one script collected during Phase 1 (see
// PageJSSession), with its document position and whether it captures
// resources on its own. Nothing runs until computeExecutionClosure has seen
// every initial script.
type classifiedScript struct {
	script            Script
	position          int
	capturesResources bool
}

// computeExecutionClosure returns every collected script at or before the
// last resource-capturing one, sorted by position, or nil if none captures
// resources. Earlier scripts are kept because a capturing script may depend
// on what they define; later ones cannot load anything themselves.
func computeExecutionClosure(collected []classifiedScript) []classifiedScript {
	lastCapturingPos := -1
	for _, cs := range collected {
		if cs.capturesResources && cs.position > lastCapturingPos {
			lastCapturingPos = cs.position
		}
	}

	if lastCapturingPos < 0 {
		return nil
	}

	var closure []classifiedScript
	for _, cs := range collected {
		if cs.position <= lastCapturingPos {
			closure = append(closure, cs)
		}
	}

	sort.Slice(closure, func(i, j int) bool {
		return closure[i].position < closure[j].position
	})

	return closure
}

// ExternalScriptTicket stands for one external script fetch the session is
// waiting on: the session cannot finish while a ticket is outstanding. The
// crawler fetches the script and then calls Complete exactly once, including
// for fetch failures and skips.
type ExternalScriptTicket struct {
	mu        sync.Mutex
	session   *PageJSSession
	scriptURL string
	position  int
	complete  bool
	attrs     map[string]string // the <script> tag's; see SetAttributes
}

// SetAttributes records the loading tag's attributes for document.currentScript,
// since the completer never sees the tag. Call it before the script is queued.
func (t *ExternalScriptTicket) SetAttributes(attrs map[string]string) {
	if t == nil {
		return
	}
	t.mu.Lock()
	t.attrs = attrs
	t.mu.Unlock()
}

// Complete settles an expected external script. Set execute to false when the
// fetch failed, the response is not JavaScript, or policy rejects execution.
func (t *ExternalScriptTicket) Complete(script Script, execute bool, cause error) error {
	if t == nil || t.session == nil {
		return ErrSessionClosed
	}

	t.mu.Lock()
	if t.complete {
		t.mu.Unlock()
		return ErrTicketAlreadyComplete
	}
	t.complete = true
	if script.Attrs == nil {
		script.Attrs = t.attrs
	}
	t.mu.Unlock()

	if script.ScriptURL == "" {
		script.ScriptURL = t.scriptURL
	}
	if script.PageURL == "" {
		script.PageURL = t.session.pageURL
	}
	script.Kind = ExternalScript

	if cause != nil || script.Source == "" {
		execute = false
	}

	return t.session.completeExternal(script, execute, cause, t.position, t.scriptURL)
}

// PageJSSession runs one page's scripts in its own goja runtime. Only the
// session's owner goroutine (run) touches the runtime; crawl workers hand it
// scripts through executions.
//
// In Phase 1 the crawler registers the page's scripts: inline ones with
// ExecuteInline, external ones with ExpectExternalScript, completing each
// ticket once its fetch settles. Nothing runs yet. Phase 1 ends once Seal has
// been called and every ticket has settled, or ScriptWaitTimeoutMs passes.
//
// In Phase 2 the session runs the execution closure (see
// computeExecutionClosure), then the scripts those inject as their fetches
// arrive. Then come drains: firing DOMContentLoaded and load and running
// queued timers and callbacks, as a browser would once the page has loaded.
// Scripts injected during a drain run in turn, followed by another drain.
// Finally the Result goes to onComplete and to Wait.
type PageJSSession struct {
	pageURL          string
	opts             Options
	runtime          *goja.Runtime
	recorder         *urlRecorder
	drain            func(stop func() bool, final bool) []error
	setCurrentScript func(script Script) func()
	scriptEvent      func(scriptURL, typ string) []error

	// executions carries scripts to the owner goroutine; done closes when
	// run returns. executions is never closed, so a late send cannot panic.
	executions chan scriptExecution
	done       chan struct{}

	// mu guards the ticket and phase bookkeeping below. pending counts
	// tickets not yet settled. closed is set when the session is sealed and
	// its last ticket settles, after which no script is accepted
	// (reopenForDynamicScripts clears it). result is the final Result,
	// stored before done closes.
	mu      sync.Mutex
	pending int
	sealed  bool
	closed  bool
	result  Result

	// settled closes once the session is sealed and every ticket acked,
	// ending awaitDynamicScripts; reopenForDynamicScripts replaces it.
	settled      chan struct{}
	settledFired bool
	// drainStart is where the latest drain's discoveries begin in
	// recorder.urls (see lifecycleDrain).
	drainStart int

	// abandoned is set when the owner gives up on outstanding tickets at the
	// ScriptWaitTimeoutMs deadline.
	abandoned bool

	// collecting is true during Phase 1, when ExecuteInline and
	// completeExternal only record scripts (or fetch errors).
	collecting      bool
	collected       []classifiedScript
	collectedErrors []error

	// phase1Ready closes once sealed && pending == 0 is first observed, i.e.
	// every initial script was collected, failed or filtered.
	phase1Ready chan struct{}
	phase1Fired bool

	// sealedCh closes when Seal is first called.
	sealedCh chan struct{}

	// dynamicScripts counts the injected scripts registered so far (capped
	// by MaxRecursiveScripts); dynamicScriptSeen holds their URLs so each is
	// registered once.
	dynamicScripts    int
	dynamicScriptSeen map[string]struct{}

	// Owner-goroutine-only: the runtime permit and running slot held (see
	// ExecutionSlots), and the crawl-deadline interrupt's stop func.
	holdsRuntime      bool
	running           bool
	stopDeadlineWatch func()

	onComplete func(Result)
}

// NewPageJSSession starts a session for pageURL and its owner goroutine; the
// runtime itself is built only when scripts start running. onComplete runs
// after the session's final drain and before Wait returns.
func NewPageJSSession(
	pageURL string,
	opts Options,
	onComplete func(Result),
) *PageJSSession {
	if opts.TimeoutMs <= 0 {
		opts.TimeoutMs = 500
	}
	if opts.MaxURLs <= 0 {
		opts.MaxURLs = 1000
	}

	recorder := newURLRecorder(pageURL, opts.MaxURLs)
	if opts.MaxMarkupBytes > 0 {
		recorder.keepMarkup(opts.MaxMarkupBytes)
	}

	// The runtime is built lazily (ensureRuntime) so a session waiting on
	// fetches or a slot costs no JS heap.
	session := &PageJSSession{
		pageURL:           pageURL,
		opts:              opts,
		recorder:          recorder,
		executions:        make(chan scriptExecution, 32),
		done:              make(chan struct{}),
		collecting:        true,
		phase1Ready:       make(chan struct{}),
		sealedCh:          make(chan struct{}),
		settled:           make(chan struct{}),
		dynamicScriptSeen: make(map[string]struct{}),
		onComplete:        onComplete,
	}
	liveSessions.Add(1)
	go session.run()
	return session
}

// liveSessions counts unfinished sessions, runtimeSessions those holding a
// runtime, and runningSessions those running JS now.
var liveSessions, runtimeSessions, runningSessions atomic.Int64

// SessionCounts reports the live, runtime-holding and running session counts.
func SessionCounts() (live, withRuntime, running int64) {
	return liveSessions.Load(), runtimeSessions.Load(), runningSessions.Load()
}

// ExpectExternalScript must be called before the script's fetch is enqueued;
// the ticket keeps the session alive until completed. position is the
// script's document-order index, or -1 if it has none.
func (s *PageJSSession) ExpectExternalScript(scriptURL string, position int) (*ExternalScriptTicket, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.closed {
		return nil, ErrSessionClosed
	}
	if s.sealed {
		return nil, ErrSessionSealed
	}

	s.pending++
	return &ExternalScriptTicket{
		session:   s,
		scriptURL: scriptURL,
		position:  position,
	}, nil
}

// ExecuteInline records an inline script at the given document position.
// Call it before Seal. During Phase 1 it only records and returns; nothing
// runs until the execution closure is computed.
func (s *PageJSSession) ExecuteInline(script Script, position int) error {
	if script.PageURL == "" {
		script.PageURL = s.pageURL
	}
	script.Kind = InlineScript

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return ErrSessionClosed
	}
	if s.sealed {
		s.mu.Unlock()
		return ErrSessionSealed
	}

	if s.collecting {
		s.collected = append(s.collected, classifiedScript{
			script:            script,
			position:          position,
			capturesResources: s.isResourceCapturing(script.Source),
		})
		s.mu.Unlock()
		return nil
	}

	request := scriptExecution{
		script:  script,
		execute: true,
		ack:     make(chan error, 1),
	}
	s.executions <- request
	s.mu.Unlock()

	return <-request.ack
}

func (s *PageJSSession) isResourceCapturing(source string) bool {
	return s.opts.IsResourceCapturing == nil || s.opts.IsResourceCapturing(source)
}

// completeExternal settles one external script fetch. During Phase 1 it
// records the script (or fetch error) and returns, except for the call that
// first sees sealed && pending == 0: it fires phase1Ready and blocks until
// the session is done. A caller may mark its queue task done on return, so
// returning earlier could let the queue look drained before onComplete
// enqueues the page's discoveries.
//
// After Phase 1 only dynamic scripts arrive; each gets the same
// resource-capturing check before being sent to the owner to run.
func (s *PageJSSession) completeExternal(script Script, execute bool, cause error, position int, requestedURL string) error {
	s.mu.Lock()

	if s.collecting {
		if cause != nil {
			s.collectedErrors = append(
				s.collectedErrors,
				fmt.Errorf("script %s fetch: %w", script.ScriptURL, cause),
			)
		} else if execute {
			s.collected = append(s.collected, classifiedScript{
				script:            script,
				position:          position,
				capturesResources: s.isResourceCapturing(script.Source),
			})
		}

		if s.pending > 0 {
			s.pending--
		}

		shouldFirePhase1 := s.sealed && s.pending == 0 && !s.phase1Fired
		if shouldFirePhase1 {
			s.phase1Fired = true
			close(s.phase1Ready)
		}
		s.mu.Unlock()

		if shouldFirePhase1 {
			// Wait for the drain and onComplete so discoveries are
			// enqueued before the caller's queue.Done.
			<-s.done
		}

		return nil
	}

	if cause == nil && execute && !s.isResourceCapturing(script.Source) {
		execute = false
	}

	// A closed session expects no more scripts, and one that abandoned its
	// tickets has given up on this one.
	if s.closed || s.abandoned {
		s.mu.Unlock()
		return ErrSessionClosed
	}
	s.mu.Unlock()

	request := scriptExecution{
		script:       script,
		execute:      execute,
		cause:        cause,
		ack:          make(chan error, 1),
		position:     position,
		requestedURL: requestedURL,
	}

	// pending stays positive until execution finishes, so the session cannot
	// settle (and stop reading executions) while this request is in flight.
	// Both steps also watch s.done: once the owner has returned (possibly
	// abandoning this ticket) nothing reads executions or writes the ack, and
	// the crawl worker would block forever.
	select {
	case s.executions <- request:
	case <-s.done:
		return ErrSessionClosed
	}

	var executionErr error
	select {
	case executionErr = <-request.ack:
	case <-s.done:
		return ErrSessionClosed
	}

	s.mu.Lock()
	if s.pending > 0 {
		s.pending--
	}
	// After abandonPending zeroes pending, pending == 0 no longer means this
	// was the last outstanding ticket, so it must not mark the session closed.
	shouldClose := s.sealed && s.pending == 0 && !s.closed && !s.abandoned
	if shouldClose {
		s.closed = true
		if !s.settledFired {
			s.settledFired = true
			close(s.settled)
		}
	}
	s.mu.Unlock()

	if shouldClose {
		<-s.done
	}

	return executionErr
}

// Seal declares that no more initial scripts will be registered. While
// tickets remain outstanding it returns at once, and the call that settles
// the last one blocks instead (see completeExternal). Otherwise Seal ends
// Phase 1 itself and blocks until the session is done.
func (s *PageJSSession) Seal() {
	s.mu.Lock()
	if s.sealed {
		shouldWait := s.phase1Fired
		s.mu.Unlock()
		if shouldWait {
			<-s.done
		}
		return
	}

	s.sealed = true
	close(s.sealedCh) // exactly once: later callers take the s.sealed branch above
	shouldFirePhase1 := s.pending == 0 && !s.phase1Fired
	if shouldFirePhase1 {
		s.phase1Fired = true
		close(s.phase1Ready)
	}
	s.mu.Unlock()

	if shouldFirePhase1 {
		<-s.done
	}
}

// Wait blocks until all expected scripts settle and the final drain finishes.
// Call Seal before Wait.
func (s *PageJSSession) Wait() Result {
	<-s.done
	s.mu.Lock()
	defer s.mu.Unlock()
	return copyResult(s.result)
}

// Pending reports how many tickets have not yet settled.
func (s *PageJSSession) Pending() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.pending
}

// abandonPending drops every outstanding ticket and returns how many. The
// owner calls it at the ScriptWaitTimeoutMs deadline.
func (s *PageJSSession) abandonPending() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	abandoned := s.pending
	s.pending = 0
	s.abandoned = true
	return abandoned
}

// run is the owner goroutine: it waits out Phase 1, runs Phase 2 and
// publishes the Result (see PageJSSession).
func (s *PageJSSession) run() {
	defer close(s.done)
	defer liveSessions.Add(-1)

	var result Result

	// Arm the deadline only once the page's scripts are registered. The wait
	// is unbounded on purpose: the crawl seals every session it opens.
	<-s.sealedCh
	waitCtx, cancelWait := context.WithTimeout(s.crawlContext(), s.scriptWaitTimeout())
	defer cancelWait()

	select {
	case <-s.phase1Ready:
	case <-waitCtx.Done():
		// Proceed with what was collected; abandonPending stops a late
		// Complete from handing work to a goroutine that has moved on.
		abandoned := s.abandonPending()
		result.Errors = append(result.Errors, fmt.Errorf(
			"page %s: gave up waiting for %d external script fetch(es) after %s",
			s.pageURL, abandoned, s.scriptWaitTimeout(),
		))
	}

	// The dynamic-script wait gets its own budget from here, so time queued
	// for a slot does not use it up.
	defer s.endExecution()
	s.beginExecution()
	dynamicCtx, cancelDynamic := context.WithTimeout(s.crawlContext(), s.scriptWaitTimeout())
	defer cancelDynamic()

	s.mu.Lock()
	collected := s.collected
	result.Errors = append(result.Errors, s.collectedErrors...)
	s.collected = nil
	s.collectedErrors = nil
	s.collecting = false
	s.mu.Unlock()

	closure := computeExecutionClosure(collected)
	for _, cs := range closure {
		if s.pastDeadline() {
			break
		}
		if s.skipScript(cs.script) {
			continue
		}
		start := len(s.recorder.urls)

		if err := s.executeScript(cs.script, s.opts.TimeoutMs); err != nil {
			result.Errors = append(result.Errors, err)
		}

		s.registerDynamicScripts(start)
	}

	s.mu.Lock()
	pendingAfterBatch := s.pending
	s.mu.Unlock()

	if pendingAfterBatch > 0 {
		// Waiting on injected scripts' fetches holds no running slot; one is
		// retaken for each script that arrives.
		s.pause()
		s.awaitDynamicScripts(dynamicCtx, &result)
	}

	result.Errors = append(result.Errors, s.lifecycleDrain(false)...)

	// Scripts injected during the drain (from a load listener or a timer)
	// run too, then another drain for what they queue: sites load consent
	// tools, tag managers and bundles from onload, and those often inject
	// further scripts from a callback in turn.
	for round := 0; round < postDrainRounds && !s.pastDeadline(); round++ {
		drainStart := s.drainStart
		if !s.reopenForDynamicScripts() {
			break
		}
		s.registerDynamicScripts(drainStart)
		s.mu.Lock()
		pending := s.pending
		s.mu.Unlock()
		if pending == 0 {
			break
		}
		s.pause()
		roundCtx, cancelRound := context.WithTimeout(s.crawlContext(), s.scriptWaitTimeout())
		s.awaitDynamicScripts(roundCtx, &result)
		cancelRound()
		result.Errors = append(result.Errors, s.lifecycleDrain(false)...)
	}
	// Long timers last: by now injected scripts have loaded or never will,
	// so a loader's load timeout fires only for a script that never came.
	result.Errors = append(result.Errors, s.lifecycleDrain(true)...)

	result.URLs = append(result.URLs, s.recorder.urls...)
	result.Necessity = s.recorder.signals.snapshot()
	result.Markup = append(result.Markup, s.recorder.markup...)
	result.MarkupDropped = s.recorder.markupDropped

	if s.opts.ErrorLogger != nil {
		for _, err := range result.Errors {
			s.opts.ErrorLogger.Printf("page=%s error=%v", s.pageURL, err)
		}
	}

	s.mu.Lock()
	s.result = copyResult(result)
	s.mu.Unlock()

	// Before the callback: it only queues what was found, and the slot can
	// start another page meanwhile.
	s.endExecution()

	if s.onComplete != nil {
		func() {
			defer func() {
				if recovered := recover(); recovered != nil && s.opts.ErrorLogger != nil {
					s.opts.ErrorLogger.Printf(
						"page=%s completion callback panic=%v",
						s.pageURL,
						recovered,
					)
				}
			}()
			s.onComplete(copyResult(result))
		}()
	}
}

// postDrainRounds bounds the rounds of scripts injected during a drain that
// are run, each followed by another drain.
const postDrainRounds = 3

// awaitDynamicScripts runs injected scripts as their fetches arrive until
// every ticket has settled or ctx expires, when the rest are abandoned. It is
// entered and left without a running slot.
func (s *PageJSSession) awaitDynamicScripts(ctx context.Context, result *Result) {
	s.mu.Lock()
	settled := s.settled
	s.mu.Unlock()
	for {
		select {
		case <-settled:
			return

		case request := <-s.executions:
			var err error
			if request.cause != nil {
				err = fmt.Errorf("script %s fetch: %w", request.script.ScriptURL, request.cause)
				result.Errors = append(result.Errors, err)
				// The page's onerror is what a loader falls back from.
				if !s.pastDeadline() && s.resume() {
					start := len(s.recorder.urls)
					result.Errors = append(result.Errors, s.fireScriptEvent(request.requestedURL, "error")...)
					s.registerDynamicScripts(start)
					s.pause()
				}
			} else if request.execute && !s.pastDeadline() && !s.skipScript(request.script) && s.resume() {
				start := len(s.recorder.urls)

				err = s.executeScript(request.script, s.scriptTimeoutMs(request.position))
				if err != nil {
					result.Errors = append(result.Errors, err)
				}
				// A script that ran, even one that threw, has loaded;
				// one cut off by its budget has not finished.
				if !isScriptTimeout(err) {
					result.Errors = append(result.Errors, s.fireScriptEvent(request.requestedURL, "load")...)
				}

				s.registerDynamicScripts(start)
				s.pause()
			}

			request.ack <- err
			close(request.ack)

		case <-ctx.Done():
			abandoned := s.abandonPending()
			result.Errors = append(result.Errors, fmt.Errorf(
				"page %s: gave up waiting for %d dynamic script fetch(es) after %s",
				s.pageURL, abandoned, s.scriptWaitTimeout(),
			))
			return
		}
	}
}

// lifecycleDrain runs a drain (lifecycle events the first time, then queued
// tasks) if the page has time and a running slot, and labels what it
// discovered. It records where it began in s.drainStart, for the scripts it
// injected. final also runs long timers (see browserStubState.lateTasks).
func (s *PageJSSession) lifecycleDrain(final bool) []error {
	s.drainStart = len(s.recorder.urls)
	var errs []error
	if !s.pastDeadline() && s.resume() {
		errs = s.safeDrain(final)
	}
	for index := s.drainStart; index < len(s.recorder.urls); index++ {
		if s.recorder.urls[index].FromScript == "" {
			s.recorder.urls[index].FromScript = "browser-lifecycle"
		}
	}
	return errs
}

// reopenForDynamicScripts clears closed so that scripts injected during a
// drain can be registered. Reopening is safe: a crawl worker that settled the
// last ticket is still blocked on s.done, so the crawl queue cannot look
// drained before the page's discoveries are enqueued. It reports false,
// changing nothing, once the session has abandoned its tickets.
func (s *PageJSSession) reopenForDynamicScripts() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.abandoned {
		return false
	}
	if s.closed && s.pending == 0 {
		s.closed = false
		s.settledFired = false
		s.settled = make(chan struct{})
	}
	return true
}

// safeDrain runs the post-script drain (lifecycle listeners, then queued
// timers and animation frames) under a wall-clock timeout with panic
// recovery. DrainBrowserTasks bounds only the number of tasks, so a callback
// that never returns (e.g. recursion through a page's Proxy trap) would
// otherwise spin the owner goroutine forever.
func (s *PageJSSession) safeDrain(final bool) (errs []error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			errs = append(errs, fmt.Errorf("browser-lifecycle drain panic: %v", recovered))
		}
	}()

	// The interrupt ends only the callback it lands in, so expiry is also
	// flagged for the drain's per-callback check. It is set before
	// interrupting so the check after an interrupted callback sees it.
	var expired atomic.Bool
	interruptFinished := make(chan struct{})
	timer := time.AfterFunc(
		time.Duration(s.drainTimeoutMs())*time.Millisecond,
		func() {
			expired.Store(true)
			s.runtime.Interrupt(interruptScriptTimeout)
			close(interruptFinished)
		},
	)
	defer func() {
		if !timer.Stop() {
			<-interruptFinished
		}
		s.runtime.ClearInterrupt()
	}()

	return s.drain(func() bool { return expired.Load() || s.pastDeadline() }, final)
}

// scriptTimeoutMs is the budget for a script at position: injected scripts
// (position -1) get DynamicScriptTimeoutMs when it is set.
func (s *PageJSSession) scriptTimeoutMs(position int) int {
	if position == -1 && s.opts.DynamicScriptTimeoutMs > 0 {
		return s.opts.DynamicScriptTimeoutMs
	}
	return s.opts.TimeoutMs
}

// drainTimeoutMs is the budget for a whole safeDrain; see Options.DrainTimeoutMs.
func (s *PageJSSession) drainTimeoutMs() int {
	if s.opts.DrainTimeoutMs > 0 {
		return s.opts.DrainTimeoutMs
	}
	return s.opts.TimeoutMs
}

// skipScript reports whether the caller asked for this external script to
// be skipped (see Options.SkipScript). Inline scripts always run.
func (s *PageJSSession) skipScript(script Script) bool {
	return script.ScriptURL != "" && s.opts.SkipScript != nil && s.opts.SkipScript(script.ScriptURL)
}

// ensureRuntime builds the runtime and installs the browser stubs, once.
func (s *PageJSSession) ensureRuntime() {
	if s.runtime != nil {
		return
	}
	runtime := goja.New()
	// goja loads a script's sourceMappingURL and fails the whole parse on a
	// non-file:// URL; source maps are never needed here.
	runtime.SetParserOptions(parser.WithDisableSourceMaps)
	// goja grows the call stack until the script's timeout instead of
	// overflowing like a browser. Against the stubs that is common (they
	// answer unknown properties with placeholder objects, so a recursive DOM
	// walk never bottoms out) and costs a great deal of memory.
	runtime.SetMaxCallStackSize(maxCallStackSize)
	s.runtime = runtime
	// Every page gets the full set of stubs, whatever its framework.
	s.drain, s.setCurrentScript, s.scriptEvent = installBrowserStubs(runtime, s.recorder, s.opts.FetchResource)
}

// beginExecution takes a runtime permit and a running slot (see
// ExecutionSlots), builds the runtime and arms the crawl-deadline interrupt.
// At the deadline it builds nothing; later steps check pastDeadline.
func (s *PageJSSession) beginExecution() {
	if !s.opts.Slots.acquireRuntime(s.crawlContext()) {
		return
	}
	s.holdsRuntime = true
	runtimeSessions.Add(1)
	s.ensureRuntime()
	s.resume()
	s.stopDeadlineWatch = s.interruptAtDeadline()
}

// pause gives up the running slot while the session waits on something other
// than JS; resume takes one back, reporting false at the deadline. Both are
// no-ops when there is nothing to give up or take.
func (s *PageJSSession) pause() {
	if !s.running {
		return
	}
	s.running = false
	runningSessions.Add(-1)
	s.opts.Slots.releaseRunning()
}

func (s *PageJSSession) resume() bool {
	if s.running || !s.holdsRuntime {
		return s.running
	}
	if !s.opts.Slots.acquireRunning(s.crawlContext()) {
		return false
	}
	s.running = true
	runningSessions.Add(1)
	return true
}

// endExecution releases what beginExecution took and drops the runtime, since
// a finished session can stay reachable from a queued ticket and its JS heap
// is its whole cost. Idempotent.
func (s *PageJSSession) endExecution() {
	if s.stopDeadlineWatch != nil {
		s.stopDeadlineWatch()
		s.stopDeadlineWatch = nil
	}
	s.pause()
	if s.holdsRuntime {
		s.holdsRuntime = false
		runtimeSessions.Add(-1)
		s.opts.Slots.releaseRuntime()
	}
	s.runtime = nil
	s.drain = nil
	s.setCurrentScript = nil
}

// crawlContext returns the crawl's context, or Background if none was given.
func (s *PageJSSession) crawlContext() context.Context {
	if s.opts.Context != nil {
		return s.opts.Context
	}
	return context.Background()
}

// pastDeadline reports whether the crawl has ended, after which the session
// runs nothing more.
func (s *PageJSSession) pastDeadline() bool {
	return s.opts.Context != nil && s.opts.Context.Err() != nil
}

// interruptAtDeadline interrupts the runtime when the crawl ends, so a running
// script stops there rather than at its own timeout. An interrupt landing
// between scripts makes the next run return at once. The returned func stops
// the watch.
func (s *PageJSSession) interruptAtDeadline() func() {
	if s.opts.Context == nil || s.runtime == nil {
		return func() {}
	}
	// Captured now: the deadline can fire after endExecution has cleared
	// s.runtime, and interrupting an idle runtime is harmless.
	runtime := s.runtime
	stop := make(chan struct{})
	go func() {
		select {
		case <-s.opts.Context.Done():
			runtime.Interrupt(interruptCrawlDeadline)
		case <-stop:
		}
	}()
	return func() { close(stop) }
}

// DefaultScriptWaitTimeoutMs bounds the wait on external script fetches when
// Options.ScriptWaitTimeoutMs is unset.
const DefaultScriptWaitTimeoutMs = 30_000

// scriptWaitTimeout returns the budget for waiting on external script fetches.
func (s *PageJSSession) scriptWaitTimeout() time.Duration {
	ms := s.opts.ScriptWaitTimeoutMs
	if ms <= 0 {
		ms = DefaultScriptWaitTimeoutMs
	}
	return time.Duration(ms) * time.Millisecond
}

// executeScript runs one script on the owner goroutine within timeoutMs
// (unless Options.TimeoutFor gives it its own budget), records its necessity
// result, credits it with the URLs it produced and scans its text for more.
func (s *PageJSSession) executeScript(script Script, timeoutMs int) (err error) {
	script.Source = SourceText(script.Source, script.Charset)
	if script.ScriptURL != "" && s.opts.TimeoutFor != nil {
		if own := s.opts.TimeoutFor(script.ScriptURL); own > 0 {
			timeoutMs = own
		}
	}
	label := script.ScriptURL
	if label == "" {
		label = "inline"
	}

	start := len(s.recorder.urls)
	timedOut := false
	// notRun marks a module goja cannot run. It is left out of the necessity
	// record, so post-parse filtering keeps it as a script that never ran
	// instead of dropping it as one that ran and did nothing.
	notRun := false
	defer func() {
		if recovered := recover(); recovered != nil {
			err = fmt.Errorf("script %s panic: %v", label, recovered)
		}
		if !notRun {
			s.recorder.signals.markResult(script.ScriptURL, err != nil, timedOut)
		}
		for index := start; index < len(s.recorder.urls); index++ {
			if s.recorder.urls[index].FromScript == "" {
				s.recorder.urls[index].FromScript = label
			}
		}
	}()

	// A budget's interrupt can land just after the script returns; it must
	// not carry over to the next one.
	defer s.runtime.ClearInterrupt()

	if s.setCurrentScript != nil {
		restore := s.setCurrentScript(script)
		defer restore()
	}

	// Signals fired by this script, including from callbacks it registers
	// that run later in the drain, are attributed to it.
	defer s.recorder.signals.enter(script.ScriptURL)()

	// Globals the script installs are attributed to it; a script that only
	// registers work for later leaves no other trace.
	globalsBefore := globalSnapshot(s.runtime)

	program, runErr := s.compileFor(label, script)
	if runErr != nil && looksLikeESModule(script.Source) {
		// goja runs classic scripts only. A module that gets here (injected
		// with type="module", say) is not run, which is not an error: its
		// text is still scanned below, and the crawler follows its imports
		// (ExtractJSModuleCandidates).
		runErr = nil
		notRun = true
	} else if runErr == nil {
		budget := s.startScriptBudget(time.Duration(timeoutMs) * time.Millisecond)
		func() {
			defer budget.stop()
			_, runErr = s.runtime.RunProgram(program)
		}()
	}

	if isScriptTimeout(runErr) {
		timedOut = true
		if script.ScriptURL != "" && s.opts.OnScriptTimeout != nil {
			s.opts.OnScriptTimeout(script.ScriptURL)
		}
	}

	noteInstalledGlobals(s.runtime, s.recorder.signals, globalsBefore)

	// The text is scanned whether or not the script ran: one that ran can
	// still hold URLs no stub saw, such as a webpack chunk whose module
	// factories run only once the app renders, or the chunk files its
	// runtime would load on demand.
	scan := scanScriptText(script)
	for _, raw := range scan.literals {
		s.recorder.record(raw, "static-scan")
		if alt := onScriptHost(script.ScriptURL, s.recorder.pageURL, raw); alt != "" {
			s.recorder.record(alt, "static-scan")
		}
	}
	for _, raw := range scan.chunks.urls(script.ScriptURL) {
		s.recorder.record(raw, "webpack-chunk")
	}

	if runErr != nil {
		return fmt.Errorf("script %s: %w", label, runErr)
	}
	return nil
}

// isScriptTimeout reports whether err is a script's budget running out.
func isScriptTimeout(err error) bool {
	var interrupted *goja.InterruptedError
	return errors.As(err, &interrupted) && interrupted.Value() == interruptScriptTimeout
}

// fireScriptEvent fires typ, "load" or "error", at the script elements the
// page made for scriptURL (see fireScriptElementEvent), under an injected
// script's budget, with what it finds attributed to the script.
func (s *PageJSSession) fireScriptEvent(scriptURL, typ string) (errs []error) {
	if s.scriptEvent == nil || scriptURL == "" {
		return nil
	}
	start := len(s.recorder.urls)
	defer func() {
		if recovered := recover(); recovered != nil {
			errs = append(errs, fmt.Errorf("script %s %s event panic: %v", scriptURL, typ, recovered))
		}
		for index := start; index < len(s.recorder.urls); index++ {
			if s.recorder.urls[index].FromScript == "" {
				s.recorder.urls[index].FromScript = scriptURL
			}
		}
	}()
	defer s.runtime.ClearInterrupt()
	defer s.recorder.signals.enter(scriptURL)()
	budget := s.startScriptBudget(time.Duration(s.scriptTimeoutMs(-1)) * time.Millisecond)
	defer budget.stop()
	return s.scriptEvent(scriptURL, typ)
}

// scriptBudget is a pending wall-clock interrupt for one script or event.
type scriptBudget struct {
	timer    *time.Timer
	finished chan struct{}
}

// startScriptBudget interrupts the runtime after budget of wall-clock time.
// Start it after compileFor, so compiling (or waiting on another page's
// compile) is not charged to the script.
func (s *PageJSSession) startScriptBudget(budget time.Duration) *scriptBudget {
	b := &scriptBudget{finished: make(chan struct{})}
	b.timer = time.AfterFunc(budget, func() {
		s.runtime.Interrupt(interruptScriptTimeout)
		close(b.finished)
	})
	return b
}

// stop ends the budget; after it returns no interrupt from it can arrive.
func (b *scriptBudget) stop() {
	if !b.timer.Stop() {
		<-b.finished
	}
}

func copyResult(result Result) Result {
	// Deep copy, so the stored result and the copies given to onComplete and
	// each Wait caller share no Necessity maps.
	necessity := make([]ScriptNecessity, 0, len(result.Necessity))
	for _, entry := range result.Necessity {
		signals := make(map[Signal]int, len(entry.Signals))
		for signal, count := range entry.Signals {
			signals[signal] = count
		}
		entry.Signals = signals
		necessity = append(necessity, entry)
	}

	return Result{
		URLs:          append([]DiscoveredURL(nil), result.URLs...),
		Errors:        append([]error(nil), result.Errors...),
		Necessity:     necessity,
		Markup:        append([]ScriptMarkup(nil), result.Markup...),
		MarkupDropped: result.MarkupDropped,
	}
}

// isDynamicExternalScript reports whether a recorded URL came from a script
// injecting another script. setAttribute("src", ...) is reported with the
// same "element.script.src" label as a .src assignment.
func isDynamicExternalScript(api string) bool {
	return api == "element.script.src" ||
		api == "element.script.appendChild"
}

// registerDynamicScripts hands each script injected since recorder.urls[start]
// to OnDynamicScript with a new ticket, once per URL and up to
// MaxRecursiveScripts per page. A ticket the crawler declines is cancelled.
func (s *PageJSSession) registerDynamicScripts(start int) {
	if s.opts.MaxRecursiveScripts <= 0 || s.opts.OnDynamicScript == nil {
		return
	}

	for index := start; index < len(s.recorder.urls); index++ {
		discovered := s.recorder.urls[index]

		if !isDynamicExternalScript(discovered.API) {
			continue
		}

		s.mu.Lock()

		if s.closed {
			s.mu.Unlock()
			continue
		}

		if s.dynamicScripts >= s.opts.MaxRecursiveScripts {
			s.mu.Unlock()
			continue
		}

		if _, seen := s.dynamicScriptSeen[discovered.URL]; seen {
			s.mu.Unlock()
			continue
		}

		s.dynamicScripts++
		s.dynamicScriptSeen[discovered.URL] = struct{}{}
		s.pending++

		ticket := &ExternalScriptTicket{
			session:   s,
			scriptURL: discovered.URL,
			position:  -1, // injected: outside the execution closure, on the dynamic budget
		}

		s.mu.Unlock()

		enqueued := s.opts.OnDynamicScript(discovered.URL, ticket)
		if !enqueued {
			s.cancelDynamicTicket(ticket)
		}
	}
}

// cancelDynamicTicket settles a ticket that was never enqueued. It runs on
// the owner goroutine, so it must never wait on s.done (closed only when
// run() returns).
func (s *PageJSSession) cancelDynamicTicket(ticket *ExternalScriptTicket) {
	if ticket == nil {
		return
	}

	ticket.mu.Lock()
	if ticket.complete {
		ticket.mu.Unlock()
		return
	}
	ticket.complete = true
	ticket.mu.Unlock()

	s.mu.Lock()
	if s.pending > 0 {
		s.pending--
	}
	// After abandonPending zeroes pending, pending == 0 no longer means this
	// was the last outstanding ticket, so it must not mark the session closed.
	shouldClose := s.sealed && s.pending == 0 && !s.closed && !s.abandoned
	if shouldClose {
		s.closed = true
		if !s.settledFired {
			s.settledFired = true
			close(s.settled)
		}
	}
	s.mu.Unlock()
}
