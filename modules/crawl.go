package modules

import (
	"fmt"
	"leapfrog/modules/jsengine"
	"log"
	"sort"
)

// PageCoreResources is how many of the resources each crawled page adds go in
// the first lane of the frontier (the crawl queue; see lane). Run-wide, set
// once at startup.
var PageCoreResources = 10

// SeedPageCoreResources is the same for a seed's own page (depth 0). There
// are few of them and each is its site's front page, so nearly all of its
// resources go first instead of waiting behind every later page's.
var SeedPageCoreResources = 1000

// coreResourcesFor returns the first-lane slots for a page at depth.
func coreResourcesFor(depth int) int {
	if depth == 0 {
		return SeedPageCoreResources
	}
	return PageCoreResources
}

// CrawlSeed processes one fetched HTML page, seed or not: it starts the
// page's JavaScript (see processPageJavaScript), then extracts candidate URLs
// from its markup and routes them to the frontier. The JS runs off the
// calling worker and may still be running when CrawlSeed returns.
// frameworks is only logged.
func CrawlSeed(
	url string,
	html string,
	frameworks []string,
	depth int,
	queue *CrawlQueue,
	policy CrawlPolicy,
	jsErrorLogger *log.Logger,
	fetcher *Fetcher,
) error {
	fmt.Fprintf(Stdout,
		"crawling %s html_bytes=%d frameworks=%v depth=%d scope_host=%s\n",
		url,
		len(html),
		frameworks,
		depth,
		policy.ScopeHost,
	)

	externalScriptURLs := processPageJavaScript(
		url,
		html,
		depth,
		queue,
		policy,
		jsErrorLogger,
		fetcher,
	)

	candidates := ParseHTMLForCandidates(url, html)

	fmt.Fprintf(Stdout, "found %d candidates on %s\n", len(candidates), url)

	routePageCandidates(url, candidates, depth, queue, policy, externalScriptURLs, coreResourcesFor(depth))

	return nil
}

// routePageCandidates routes a page's candidates: resources to the frontier at
// the page's depth, links to the next depth through AllowsPage, and frames on
// a seed-host page as part of that page. skip names URLs already handled,
// such as scripts the page's JS session manages.
//
// The first priorityLeft resources the page adds go in the frontier's first
// lane (see lane), excluding video and audio (each a range fetch of up to
// MediaRangeBytes); the slots left are returned.
func routePageCandidates(
	pageURL string,
	candidates []FetchCandidate,
	depth int,
	queue *CrawlQueue,
	policy CrawlPolicy,
	skip map[string]struct{},
	priorityLeft int,
) int {
	for _, candidate := range candidates {
		if _, managed := skip[candidate.URL]; managed {
			continue
		}
		decision, reason := DecideFetch(candidate, policy.Goals)

		fmt.Fprintf(Stdout,
			"  - candidate kind=%s source=%s url=%s decision=%s\n",
			candidate.Kind,
			candidate.Source,
			candidate.URL,
			decision,
		)

		switch decision {
		case DecisionFetchResource:
			if !policy.AllowsResource(candidate.URL) {
				fmt.Fprintf(Stdout, "    -> skip resource by policy: %s\n", candidate.URL)
				continue
			}
			priority := priorityLeft > 0 && candidate.Kind != CandidateMedia
			queued := queue.Enqueue(CrawlTask{
				URL:              candidate.URL,
				ParentURL:        pageURL,
				Kind:             TaskResource,
				ResourceKind:     candidate.Kind,
				DiscoveredKind:   candidate.Kind,
				Source:           candidate.Source,
				Depth:            depth,
				Policy:           policy,
				IsMediaCandidate: candidate.Kind == CandidateMedia,
				Priority:         priority,
			})
			// Counted only when this page is the one adding it: a resource
			// another page already queued is not one more to capture here.
			if queued && priority {
				priorityLeft--
			}

		case DecisionCrawlPage:
			// A frame on a seed-host page is part of that page: fetched at its
			// depth wherever it is hosted, taking a first-lane slot. Its own
			// links still go through AllowsPage. A frame on an off-site page
			// (an ad inside an ad) is treated as a link.
			if candidate.Kind == CandidateFrame && HostOf(pageURL) == policy.ScopeHost {
				priority := priorityLeft > 0
				queued := queue.Enqueue(CrawlTask{
					URL:              candidate.URL,
					ParentURL:        pageURL,
					Kind:             TaskPage,
					ResourceKind:     CandidatePage,
					DiscoveredKind:   candidate.Kind,
					Source:           candidate.Source,
					Depth:            depth,
					Policy:           policy,
					IsMediaCandidate: true,
					Priority:         priority,
				})
				if queued && priority {
					priorityLeft--
				}
				break
			}

			nextDepth := depth + 1

			if !policy.AllowsPage(candidate.URL, nextDepth) {
				fmt.Fprintf(Stdout, "    -> skip page by policy: %s\n", candidate.URL)
				continue
			}

			queue.Enqueue(CrawlTask{
				URL:              candidate.URL,
				ParentURL:        pageURL,
				Kind:             TaskPage,
				ResourceKind:     CandidatePage,
				DiscoveredKind:   candidate.Kind,
				Source:           candidate.Source,
				Depth:            nextDepth,
				Policy:           policy,
				IsMediaCandidate: candidate.Kind == CandidateFrame,
			})

		case DecisionSkip:
			fmt.Fprintf(Stdout, "    -> skip: %s reason=%s\n", candidate.URL, reason)
		}
	}
	return priorityLeft
}

// maxScriptMarkupBytes is how much markup one page's scripts may hand over
// (see routeScriptMarkup).
const maxScriptMarkupBytes = 2 << 20

// routeScriptMarkup extracts candidates from HTML and CSS a page's scripts
// wrote (e.g. an <img src> assigned via innerHTML) and routes them like the
// page's own. A <script src> is kept only if document.write() wrote it, since
// browsers neither run nor fetch scripts inserted otherwise. Returns the
// first-lane slots left from priorityLeft.
func routeScriptMarkup(
	pageURL string,
	markup []jsengine.ScriptMarkup,
	depth int,
	queue *CrawlQueue,
	policy CrawlPolicy,
	priorityLeft int,
) int {
	for _, written := range markup {
		var candidates []FetchCandidate
		switch written.Kind {
		case jsengine.MarkupHTML:
			ScriptStats.MarkupHTML.Add(1)
			candidates = ParseHTMLForCandidates(pageURL, written.Text)
		case jsengine.MarkupCSS:
			ScriptStats.MarkupCSS.Add(1)
			candidates = ExtractCSSCandidates(pageURL, pageURL, written.Text)
		}

		kept := candidates[:0]
		for _, candidate := range candidates {
			if candidate.Source == "script[src]" && written.API != "document.write" {
				continue
			}
			candidate.Source = "js:" + written.API + ":" + candidate.Source
			kept = append(kept, candidate)
		}
		ScriptStats.MarkupCandidates.Add(int64(len(kept)))
		priorityLeft = routePageCandidates(pageURL, kept, depth, queue, policy, nil, priorityLeft)
	}
	return priorityLeft
}

// CrawlFeed is CrawlSeed's counterpart for RSS/Atom responses.
func CrawlFeed(
	feedURL string,
	body string,
	depth int,
	queue *CrawlQueue,
	policy CrawlPolicy,
) error {
	candidates := ExtractFeedCandidates(feedURL, body)

	fmt.Fprintf(Stdout, "found %d candidates in feed %s\n", len(candidates), feedURL)

	for _, candidate := range candidates {
		decision, reason := DecideFetch(candidate, policy.Goals)

		fmt.Fprintf(Stdout,
			"  - candidate kind=%s source=%s url=%s decision=%s\n",
			candidate.Kind,
			candidate.Source,
			candidate.URL,
			decision,
		)

		switch decision {
		case DecisionFetchResource:
			if !policy.AllowsResource(candidate.URL) {
				fmt.Fprintf(Stdout, "    -> skip resource by policy: %s\n", candidate.URL)
				continue
			}
			queue.Enqueue(CrawlTask{
				URL:              candidate.URL,
				ParentURL:        feedURL,
				Kind:             TaskResource,
				ResourceKind:     candidate.Kind,
				DiscoveredKind:   candidate.Kind,
				Source:           candidate.Source,
				Depth:            depth,
				Policy:           policy,
				IsMediaCandidate: candidate.Kind == CandidateMedia,
			})

		case DecisionCrawlPage:
			nextDepth := depth + 1

			if !policy.AllowsPage(candidate.URL, nextDepth) {
				fmt.Fprintf(Stdout, "    -> skip page by policy: %s\n", candidate.URL)
				continue
			}

			queue.Enqueue(CrawlTask{
				URL:            candidate.URL,
				ParentURL:      feedURL,
				Kind:           TaskPage,
				ResourceKind:   CandidatePage,
				DiscoveredKind: candidate.Kind,
				Source:         candidate.Source,
				Depth:          nextDepth,
				Policy:         policy,
			})

		case DecisionSkip:
			fmt.Fprintf(Stdout, "    -> skip: %s reason=%s\n", candidate.URL, reason)
		}
	}

	return nil
}

// orderScriptsForExecution sorts scripts into browser execution order:
// deferred and async external scripts run after all synchronous ones,
// keeping their relative order. A browser runs an async script whenever it
// arrives, which in practice is after the page's inline scripts have run, and
// pages are written for that: an inline script often defines what an async
// one calls. defer and async have no effect on inline scripts.
func orderScriptsForExecution(scripts []jsengine.Script) []jsengine.Script {
	sort.SliceStable(scripts, func(i, j int) bool {
		return !runsAfterParsing(scripts[i]) && runsAfterParsing(scripts[j])
	})
	return scripts
}

// runsAfterParsing reports whether script is an external defer or async
// script, which doesn't block the parser.
func runsAfterParsing(script jsengine.Script) bool {
	if script.Kind != jsengine.ExternalScript {
		return false
	}
	_, async := script.Attrs["async"]
	return script.Defer || async
}

// processPageJavaScript runs a page's scripts in a jsengine session, against
// a stub DOM, and enqueues the URLs and markup they produce. External scripts
// are fetched as frontier tasks carrying a ticket the session waits on, so
// the page's JS finishes on another goroutine after this returns. It returns
// the external script URLs the session manages, so the caller does not
// route them again.
func processPageJavaScript(
	pageURL string,
	htmlBody string,
	depth int,
	queue *CrawlQueue,
	policy CrawlPolicy,
	jsErrorLogger *log.Logger,
	fetcher *Fetcher,
) map[string]struct{} {
	scripts := orderScriptsForExecution(ExtractScriptsFromHTML(pageURL, htmlBody))

	externalURLs := make(map[string]struct{})

	// Only with the post-parse filter on: it holds each script's archival
	// decision, and so its WARC record, until the page's JS has finished
	// running (see ScriptArchiveRegistry).
	var scriptArchive *ScriptArchiveRegistry
	if PostparseFilteringEnabled {
		scriptArchive = NewScriptArchiveRegistry(pageURL, policy.Goals)
	}

	var scriptSources *ScriptSourceCache
	var scriptPrograms *jsengine.ProgramCache
	var slowScripts *SlowScripts
	var consentScripts *ConsentScripts
	if fetcher != nil {
		scriptSources = fetcher.ScriptSources
		scriptPrograms = fetcher.ScriptPrograms
		slowScripts = fetcher.SlowScripts
		consentScripts = fetcher.ConsentScripts
	}
	var slots *jsengine.ExecutionSlots
	if fetcher != nil {
		slots = fetcher.JSSlots
	}

	// The session holds the queue open until its scripts have run and their
	// discoveries are enqueued, so no worker has to wait on it. Once the
	// crawl has ended, no hold is taken and the page's JS is not run.
	if !queue.Hold() {
		return externalURLs
	}

	// maxRealFetches bounds the blocking HTTP round-trips one page's JS can
	// trigger via FetchResource (below). realFetches needs no lock: the
	// session runs on a single goroutine (see jsengine.NewPageJSSession).
	const maxRealFetches = 8
	realFetches := 0

	session := jsengine.NewPageJSSession(
		pageURL,
		jsengine.Options{
			TimeoutMs:              1500,
			DynamicScriptTimeoutMs: 2000,
			DrainTimeoutMs:         3000,
			ScriptWaitTimeoutMs:    30_000,
			MaxURLs:                1000,
			MaxMarkupBytes:         maxScriptMarkupBytes,
			ErrorLogger:            jsErrorLogger,
			MaxRecursiveScripts:    20,
			IsResourceCapturing:    IsResourceCapturing,
			// Stop this page's JS at the crawl's deadline so it cannot hold
			// shutdown open.
			Context: queue.Context(),
			// A script that keeps exhausting its budget is skipped on later
			// pages (see SlowScripts). Timeouts are recorded as they happen
			// and checked just before each script runs. Consent scripts
			// instead get a long budget on a few pages per site (see
			// ConsentScripts).
			OnScriptTimeout: func(scriptURL string) {
				if isConsentScript(scriptURL) {
					consentScripts.TimedOut(pageURL, scriptURL)
					return
				}
				slowScripts.Mark(scriptURL)
			},
			TimeoutFor: func(scriptURL string) int {
				if isConsentScript(scriptURL) {
					return consentScriptTimeoutMs
				}
				return 0
			},
			Programs: scriptPrograms,
			Slots:    slots,
			SkipScript: func(scriptURL string) bool {
				if isConsentScript(scriptURL) {
					if !consentScripts.Claim(pageURL, scriptURL) {
						ScriptStats.SkippedConsent.Add(1)
						return true
					}
					return false
				}
				if slowScripts.Has(scriptURL) {
					ScriptStats.SkippedSlow.Add(1)
					return true
				}
				return false
			},
			// OnDynamicScript is called for a <script src> a page script
			// inserts. Returning true takes the ticket, which must then be
			// completed; on false the session settles it itself.
			OnDynamicScript: func(scriptURL string, ticket *jsengine.ExternalScriptTicket) bool {
				// Claim marks this page as the one fetching the script for the
				// script cache. Enqueue applies the pre-fetch filter and
				// reports a drop as enqueued=false.
				claimed := scriptSources.Claim(scriptURL)
				enqueued := queue.Enqueue(CrawlTask{
					URL:            scriptURL,
					ParentURL:      pageURL,
					Kind:           TaskResource,
					ResourceKind:   CandidateScript,
					DiscoveredKind: CandidateScript,
					Source:         "js:dynamic-script",
					Depth:          depth,
					Policy:         policy,
					JSTicket:       ticket,
					ScriptArchive:  scriptArchive,
				})

				if enqueued {
					return true
				}
				if claimed {
					scriptSources.Fail(scriptURL)
				}

				// Already fetched for another page, most likely: run it
				// from the script cache. Called on the session's own
				// goroutine, so the ticket is completed off it.
				if settleSkippedScript(scriptSources, slowScripts, queue, ticket, pageURL, scriptURL, true) {
					return true
				}

				// Not a script error: the injected script is queued for
				// another page and will not run on this one.
				fmt.Fprintf(Stdout, "dynamic script not run page=%s script=%s reason=queued-elsewhere\n",
					pageURL, scriptURL)

				return false
			},
			// FetchResource gives fetch()/XHR calls a real response, so
			// response-driven logic (e.g. a webpack chunk manifest) can decide
			// what to load next.
			FetchResource: func(rawURL string, headers map[string]string) (jsengine.RealFetchResult, bool) {
				// This path never reaches Enqueue, so ShouldFetchResource is
				// the enforcement point here. Kind is inferred from the URL;
				// the initiator lets the ad/tracker rule tell first from
				// third party.
				candidate := FetchCandidate{
					URL:          rawURL,
					Source:       "js:fetch",
					InitiatorURL: pageURL,
					Depth:        depth,
				}
				keep, reason := ShouldFetchResource(candidate, policy.Goals)
				if !keep {
					fmt.Fprintf(Stdout, "prefetch-filtered kind=%s reason=%s url=%s\n",
						inferCandidateKind(rawURL), reason, rawURL)
				}
				if fetcher == nil || !policy.AllowsResource(rawURL) || !keep {
					return jsengine.RealFetchResult{}, false
				}
				if realFetches >= maxRealFetches {
					return jsengine.RealFetchResult{}, false
				}
				realFetches++

				meta := fetcher.FetchForScript(rawURL, CandidateOther, pageURL, headers)
				if meta.Error != nil {
					if jsErrorLogger != nil {
						jsErrorLogger.Printf("page=%s js-real-fetch=%s error=%v", pageURL, rawURL, meta.Error)
					}
					return jsengine.RealFetchResult{}, false
				}

				fmt.Fprintf(Stdout,
					"JS REAL FETCH url=%s status=%d bytes=%d content_type=%q\n",
					rawURL, meta.StatusCode, meta.BodyBytes, meta.ContentType,
				)

				return jsengine.RealFetchResult{
					StatusCode:  meta.StatusCode,
					ContentType: meta.ContentType,
					Body:        meta.Body,
				}, true
			},
		},
		func(result jsengine.Result) {
			defer queue.Done()
			noteSessionResult(len(scripts), result)

			// The page's scripts have run, so their archival decisions can
			// be made.
			scriptArchive.Sweep(result)

			// Script-discovered resources get first-lane slots of their own,
			// as many as the page's HTML, ahead of further pages.
			priorityLeft := coreResourcesFor(depth)
			for _, discovered := range result.URLs {
				enqueueJSDiscoveredURL(
					discovered,
					pageURL,
					depth,
					queue,
					policy,
					&priorityLeft,
				)
			}
			routeScriptMarkup(pageURL, result.Markup, depth, queue, policy, priorityLeft)
			ScriptStats.MarkupDropped.Add(int64(result.MarkupDropped))
		},
	)

	// Inline scripts run in document order; deferred and async external
	// scripts run after every synchronous one (see orderScriptsForExecution).
	for i, script := range scripts {
		switch script.Kind {
		case jsengine.InlineScript:
			if err := session.ExecuteInline(script, i); err != nil &&
				jsErrorLogger != nil {
				jsErrorLogger.Printf(
					"page=%s inline-script error=%v",
					pageURL,
					err,
				)
			}

		case jsengine.ExternalScript:
			if script.ScriptURL == "" {
				continue
			}

			externalURLs[script.ScriptURL] = struct{}{}

			// Enqueue applies the pre-fetch filter; a drop returns
			// enqueued=false below and the ticket is settled there.
			ticket, err := session.ExpectExternalScript(
				script.ScriptURL,
				i,
			)
			if err != nil {
				if jsErrorLogger != nil {
					jsErrorLogger.Printf(
						"page=%s script=%s expectation-error=%v",
						pageURL,
						script.ScriptURL,
						err,
					)
				}
				continue
			}
			ticket.SetAttributes(script.Attrs)

			claimed := scriptSources.Claim(script.ScriptURL)
			enqueued := queue.Enqueue(CrawlTask{
				URL:            script.ScriptURL,
				ParentURL:      pageURL,
				Kind:           TaskResource,
				ResourceKind:   CandidateScript,
				DiscoveredKind: CandidateScript,
				Source:         "script[src]",
				Depth:          depth,
				Policy:         policy,
				JSTicket:       ticket,
				ScriptArchive:  scriptArchive,
			})

			if !enqueued {
				if claimed {
					scriptSources.Fail(script.ScriptURL)
				}
				// A rejected or duplicate entry must still settle, from the
				// script cache if another page fetched it. This runs before
				// Seal, so completing in place cannot block.
				settleSkippedScript(scriptSources, slowScripts, queue, ticket, pageURL, script.ScriptURL, false)
			}
		}
	}

	// No more initial external scripts will be registered. Sealing can run
	// the whole session (it does when nothing is pending), so it runs off
	// this worker; the session's own hold keeps the queue open meanwhile.
	go session.Seal()

	return externalURLs
}

// settleSkippedScript completes the ticket of an external script the frontier
// will not fetch for this page, from the script cache when it has a source,
// and reports whether it took the ticket. A source still being fetched for
// another page is awaited with the queue held open. With nothing to run, the
// ticket is completed empty or, when async, left to the caller.
//
// async completes the ticket off the calling goroutine: a dynamic script is
// registered from its session's goroutine, which must never block, and
// completing a ticket can block until the session finishes.
func settleSkippedScript(
	cache *ScriptSourceCache,
	slow *SlowScripts,
	queue *CrawlQueue,
	ticket *jsengine.ExternalScriptTicket,
	pageURL string,
	scriptURL string,
	async bool,
) bool {
	complete := func(source string) {
		_ = ticket.Complete(
			jsengine.Script{
				PageURL:   pageURL,
				ScriptURL: scriptURL,
				Source:    source,
			},
			source != "",
			nil,
		)
	}

	// Nothing to run: the ticket is completed empty, or handed back.
	nothing := func() bool {
		if async {
			return false
		}
		complete("")
		return true
	}

	missed := func() bool {
		if cache != nil {
			ScriptStats.CacheMissed.Add(1)
		}
		return nothing()
	}

	if cache == nil {
		return nothing()
	}

	// Ads, trackers and scripts known to exhaust their budget are not re-run
	// from the cache (each ran once, on the first page that loaded it). A
	// re-run mostly requests files already archived, adding per-page beacon
	// URLs and timeouts. Consent tools are unaffected: classifyAdOrTracker
	// counts them as infrastructure.
	if ad, _ := classifyAdOrTracker(scriptURL, pageURL); ad {
		ScriptStats.SkippedAd.Add(1)
		return nothing()
	}
	if slow.Has(scriptURL) {
		ScriptStats.SkippedSlow.Add(1)
		return nothing()
	}

	if !queue.Hold() {
		return missed()
	}

	source, status := cache.Take(scriptURL, func(source string) {
		// On its own goroutine (see notify), holding the queue open.
		defer queue.Done()
		if source == "" {
			ScriptStats.CacheMissed.Add(1)
		} else {
			ScriptStats.CacheAwaited.Add(1)
		}
		complete(source)
	})

	switch status {
	case ScriptSourceCached:
		ScriptStats.CacheServed.Add(1)
		if async {
			go func() {
				defer queue.Done()
				complete(source)
			}()
			return true
		}
		queue.Done()
		complete(source)
		return true

	case ScriptSourceAwaited:
		return true

	default:
		queue.Done()
		return missed()
	}
}
