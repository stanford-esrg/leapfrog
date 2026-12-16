package modules

import (
	"context"
	"fmt"
	"leapfrog/modules/jsengine"
	"log"
	"os"
	"sync"
)

// StartCrawlWorkers spawns numWorkers goroutines pulling tasks off queue and
// returns a WaitGroup done once all have returned. Cancelling ctx stops new
// tasks but never aborts an in-flight fetch, so callers must wait on the group
// before closing shared resources such as the WARC client.
func StartCrawlWorkers(
	fetcher *Fetcher,
	queue *CrawlQueue,
	numWorkers int,
	jsErrorLogger *log.Logger,
	ctx context.Context,
) *sync.WaitGroup {
	var workersWG sync.WaitGroup

	for workerID := 0; workerID < numWorkers; workerID++ {
		workersWG.Add(1)

		go func(workerID int) {
			defer workersWG.Done()

			for {
				if ctx.Err() != nil {
					return
				}

				// Next returns false once the queue has closed or ctx is done.
				task, ok := queue.Next(ctx)
				if !ok {
					return
				}

				func() {
					defer queue.Done()

					processCrawlTask(
						ctx,
						fetcher,
						queue,
						task,
						workerID,
						jsErrorLogger,
					)
				}()
			}
		}(workerID)
	}

	return &workersWG
}

// processCrawlTask fetches one task and acts on the response. A resource's
// CSS or JS is scanned for further resources, and a script a page is waiting
// for is handed to that page's JS session through its ticket
// (CrawlTask.JSTicket). A page is crawled as HTML (CrawlSeed) or as a feed.
func processCrawlTask(
	ctx context.Context,
	fetcher *Fetcher,
	queue *CrawlQueue,
	task CrawlTask,
	workerID int,
	jsErrorLogger *log.Logger,
) {
	var (
		meta   PageMetadata
		parsed ParsedOutcome

		// handedToPage is set once this script's archival decision belongs to
		// its page's session rather than to this worker.
		handedToPage bool
	)

	// Every exit must settle the fetch's pending archival decision (whether
	// its WARC record is kept; see ArchiveLedger). Until then the record is
	// held out of the archive, along with any revisits of it (header-only
	// records pointing at its payload). FilterPostparse decides, now that the
	// response has been parsed.
	defer func() {
		if meta.Archive == nil {
			return
		}

		// The page owns this one now, and will settle it once its JS has run.
		if handedToPage {
			return
		}

		keep, reason := FilterPostparse(meta, parsed, task.Policy.Goals)
		meta.Archive.Resolve(keep)

		if !keep {
			fmt.Fprintf(Stdout,
				"postparse-filtered worker=%d url=%s reason=%s\n",
				workerID,
				task.URL,
				reason,
			)
		}
	}()

	// Pages waiting on the script cache for this URL must hear back however
	// the task ends, or they hold the queue open until their sessions time
	// out. Fail is a no-op after Put.
	if task.Kind == TaskResource && fetcher.ScriptSources != nil {
		defer fetcher.ScriptSources.Fail(task.URL)
	}

	// Media candidates (e.g. a YouTube iframe or a <video src>) try a media
	// download if it serves the goals, judged by the media classifier even
	// for iframes and even with PrefetchFilteringEnabled off. Otherwise the
	// task falls through to a normal fetch.
	if task.IsMediaCandidate && fetcher.MediaDownloader != nil &&
		IsResourceImportant(FetchCandidate{
			URL:          task.URL,
			Kind:         CandidateMedia,
			InitiatorURL: task.ParentURL,
			Depth:        task.Depth,
		}, task.Policy.Goals) {
		if tryMediaDownload(fetcher, task, workerID) {
			return
		}
		// Not extractable (e.g. a maps iframe): fetch it normally.
	}

	meta = fetcher.Fetch(task.URL, task.ResourceKind, task.ParentURL)

	if task.Kind == TaskPage && meta.Error == nil && IsChallengeResponse(meta) {
		meta = TryBrowserClearanceAndRetry(ctx, fetcher, task, meta)
	}

	if meta.RevisitError != nil && jsErrorLogger != nil {
		jsErrorLogger.Printf(
			"worker=%d url=%s revisit-error=%v",
			workerID,
			task.URL,
			meta.RevisitError,
		)
	}

	if meta.Error != nil {
		fmt.Fprintf(Stdout,
			"worker=%d fetch error url=%s err=%v\n",
			workerID,
			task.URL,
			meta.Error,
		)

		if task.JSTicket != nil {
			fetcher.ScriptSources.Fail(task.URL)

			// Async: completing a ticket can wait on the page's session.
			completeTicket(task.JSTicket, jsengine.Script{
				PageURL:   task.ParentURL,
				ScriptURL: task.URL,
			}, false, meta.Error, nil)
		}

		return
	}

	// A redirected fetch has captured its target and every hop, so later
	// links to them are not fetched again.
	if meta.FinalURL != "" && meta.FinalURL != task.URL {
		queue.MarkSeen(CrawlTask{
			URL:    meta.FinalURL,
			Kind:   task.Kind,
			Depth:  task.Depth,
			Policy: task.Policy,
		})
	}
	for _, hop := range meta.RedirectHops {
		queue.MarkSeen(CrawlTask{
			URL:    hop,
			Kind:   task.Kind,
			Depth:  task.Depth,
			Policy: task.Policy,
		})
	}

	// Stopped at a redirect to an already-seen page (see
	// StopRedirectsAtCrawledPages); that page is crawled by its own task.
	if task.Kind == TaskPage && isRedirectStatus(meta) {
		fmt.Fprintf(Stdout,
			"worker=%d redirect to a crawled page url=%s status=%d location=%s\n",
			workerID,
			task.URL,
			meta.StatusCode,
			meta.Headers.Get("Location"),
		)
		return
	}

	cacheLabel := "network"
	if meta.FromCache {
		cacheLabel = "cache"
	}

	if task.Kind == TaskResource {
		// Leaf resources (images, fonts, video) stay Parsed=false.
		parsed.Kind = task.ResourceKind

		fmt.Fprintf(Stdout,
			"worker=%d fetched resource source=%s url=%s status=%s bytes=%d content_type=%q\n",
			workerID,
			cacheLabel,
			task.URL,
			meta.Status,
			meta.BodyBytes,
			meta.ContentType,
		)

		if IsCSSContentType(meta.ContentType) {
			cssBaseURL := meta.FinalURL
			if cssBaseURL == "" {
				cssBaseURL = meta.URL
			}
			// The linking page, not the stylesheet, is the initiator, so a
			// third-party CDN is not the initiator of its own assets.
			candidates := ExtractCSSCandidates(cssBaseURL, task.ParentURL, string(meta.Body))

			parsed.Parsed = true
			parsed.CandidatesFound = len(candidates)

			for _, candidate := range candidates {
				decision, reason := DecideFetch(candidate, task.Policy.Goals)
				if decision != DecisionFetchResource {
					fmt.Fprintf(Stdout, "prefetch-filtered kind=%s reason=%s url=%s\n",
						candidate.Kind, reason, candidate.URL)
					continue
				}

				if !task.Policy.AllowsResource(candidate.URL) {
					continue
				}

				queue.Enqueue(CrawlTask{
					URL:            candidate.URL,
					ParentURL:      task.ParentURL,
					Kind:           TaskResource,
					ResourceKind:   candidate.Kind,
					DiscoveredKind: candidate.Kind,
					Source:         candidate.Source,
					Depth:          task.Depth,
					Policy:         task.Policy,
					// Fonts are few and render every page using the
					// stylesheet, so they get priority; images wait.
					Priority: candidate.Kind == CandidateFont,
				})
			}
		}

		if IsJavaScriptContentType(meta.ContentType) {
			noteScriptFetched()

			// Cache the source for other pages (see ScriptSourceCache) before
			// completing the ticket, which can block. Only untruncated 2xx
			// bodies are cached, or a fragment would run on every page.
			if meta.StatusCode >= 200 && meta.StatusCode < 300 && !meta.Truncated {
				fetcher.ScriptSources.Put(task.URL, fetchedScriptText(meta))
			}

			jsBaseURL := meta.FinalURL
			if jsBaseURL == "" {
				jsBaseURL = meta.URL
			}
			// See the CSS branch: the page, not the script, is the initiator.
			candidates := ExtractJSModuleCandidates(jsBaseURL, task.ParentURL, string(meta.Body))

			for _, candidate := range candidates {
				decision, reason := DecideFetch(candidate, task.Policy.Goals)
				if decision != DecisionFetchResource {
					fmt.Fprintf(Stdout, "prefetch-filtered kind=%s reason=%s url=%s\n",
						candidate.Kind, reason, candidate.URL)
					continue
				}

				if !task.Policy.AllowsResource(candidate.URL) {
					continue
				}

				queue.Enqueue(CrawlTask{
					URL:            candidate.URL,
					ParentURL:      task.ParentURL,
					Kind:           TaskResource,
					ResourceKind:   candidate.Kind,
					DiscoveredKind: candidate.Kind,
					Source:         candidate.Source,
					Depth:          task.Depth,
					Policy:         task.Policy,
				})
			}
		}

		if task.JSTicket != nil {
			execute := IsJavaScriptContentType(meta.ContentType)

			noteScriptHanded(execute)

			// Whether the script ran, and what it did, is settled later by
			// ScriptArchiveRegistry.Sweep.
			parsed.Parsed = IsJavaScriptContentType(meta.ContentType)
			parsed.HandedForExecution = execute

			// Hand over before completing the ticket: that can let the
			// session run and sweep at once, and a later hand-off would miss
			// its evidence.
			if execute && meta.Archive != nil {
				handedToPage = task.ScriptArchive.Hand(
					task.URL,
					meta.Archive,
					meta,
					parsed,
				)
			}

			source := ""
			if execute {
				source = fetchedScriptText(meta)
			}

			completeTicket(task.JSTicket, jsengine.Script{
				PageURL:   task.ParentURL,
				ScriptURL: task.URL,
				Source:    source,
			}, execute, nil, func(err error) {
				if jsErrorLogger != nil {
					jsErrorLogger.Printf(
						"worker=%d page=%s script=%s complete-ticket-error=%v",
						workerID,
						task.ParentURL,
						task.URL,
						err,
					)
				}
			})
		}

		return
	}

	if task.Kind != TaskPage {
		fmt.Fprintf(Stdout,
			"worker=%d unknown task kind=%s url=%s\n",
			workerID,
			task.Kind,
			task.URL,
		)
		return
	}

	fmt.Fprintf(Stdout,
		"worker=%d fetched page source=%s url=%s status=%s bytes=%d content_type=%q\n",
		workerID,
		cacheLabel,
		task.URL,
		meta.Status,
		meta.BodyBytes,
		meta.ContentType,
	)

	if IsFeedContentType(meta.ContentType) {
		// meta.HTML is set only for HTML; a feed's XML is in meta.Body.
		if err := CrawlFeed(meta.FinalURL, string(meta.Body), task.Depth, queue, task.Policy); err != nil {
			fmt.Fprintf(Stdout,
				"worker=%d feed crawl error url=%s err=%v\n",
				workerID,
				task.URL,
				err,
			)
		}
		return
	}

	if !looksLikeHTML(meta.ContentType) {
		fmt.Fprintf(Stdout,
			"worker=%d skip non-html page url=%s content_type=%q\n",
			workerID,
			task.URL,
			meta.ContentType,
		)
		return
	}

	if err := CrawlSeed(
		meta.FinalURL,
		meta.HTML,
		meta.Frameworks,
		task.Depth,
		queue,
		task.Policy,
		jsErrorLogger,
		fetcher,
	); err != nil {
		fmt.Fprintf(Stdout,
			"worker=%d crawl error url=%s err=%v\n",
			workerID,
			task.URL,
			err,
		)
	}
}

// tryMediaDownload extracts media (e.g. a YouTube embed or an HLS/DASH
// manifest) from task.URL via fetcher.MediaDownloader and archives it. It
// returns false if the URL is not extractable, and the caller should fetch it
// normally.
//
// It bypasses the archive ledger (see ArchiveLedger) on purpose: it writes a
// WARC "resource" record, which nothing dedupes against, and the goal check
// at the call site has already decided archival. The record is built in
// memory, so a downloaded video is held in RAM while it is written.
func tryMediaDownload(fetcher *Fetcher, task CrawlTask, workerID int) bool {
	result, err := fetcher.MediaDownloader.Download(context.Background(), task.URL)
	if err != nil {
		return false
	}
	defer os.RemoveAll(result.TmpDir)

	file, err := os.Open(result.FilePath)
	if err != nil {
		fmt.Fprintf(Stdout,
			"worker=%d media download open error url=%s err=%v\n",
			workerID,
			task.URL,
			err,
		)
		return false
	}
	defer file.Close()

	fmt.Fprintf(Stdout,
		"worker=%d downloaded media url=%s resolved=%s title=%q bytes=%d\n",
		workerID,
		task.URL,
		result.ResolvedURL,
		result.Title,
		result.BodyBytes,
	)

	if fetcher.RecordWriter != nil {
		target := result.ResolvedURL
		if target == "" {
			target = task.URL
		}

		var extraHeaders map[string]string
		if task.ParentURL != "" {
			extraHeaders = map[string]string{"WARC-Referer": task.ParentURL}
		}

		fetcher.RecordWriter.WriteRecordWithHeaders(
			target,
			"resource",
			result.ContentType,
			extraHeaders,
			"",
			file,
		)
	}

	return true
}

// completeTicket completes ticket on a new goroutine, since Complete can block
// until the page's session finishes; the session holds the crawl queue open
// itself. onError, if set, is told of a failed completion.
func completeTicket(
	ticket *jsengine.ExternalScriptTicket,
	script jsengine.Script,
	execute bool,
	cause error,
	onError func(error),
) {
	go func() {
		if err := ticket.Complete(script, execute, cause); err != nil && onError != nil {
			onError(err)
		}
	}()
}
