package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"runtime/pprof"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"leapfrog/modules"
	"leapfrog/modules/jsengine"

	warc "github.com/internetarchive/gowarc"
)

func main() {
	flag.Usage = func() {
		fmt.Fprintf(flag.CommandLine.Output(), "usage: leapfrog --seeds FILE [flags]\n\nflags:\n")
		flag.PrintDefaults()
	}
	seedsFile := flag.String("seeds", "", "crawl job: a Brozzler-style YAML file of seed URLs (required)")
	outDir := flag.String("out-dir", "", "directory for WARC files and logs (default: current directory)")
	logFile := flag.String("log-file", "", "write the full log here and print progress to stdout (default: when stdout is a terminal, <out-dir>/leapfrog-<time>.log; otherwise the full log goes to stdout)")
	workers := flag.Int("workers", 100, "number of concurrent fetch workers")
	maxDepth := flag.Int("max-depth", 1, "link hops from each seed, for seeds whose YAML sets no scope.max_hops")
	jsSlots := flag.Int("js-slots", 2*runtime.NumCPU(), "pages that may run JavaScript at once; bounds JS CPU and memory (0: no bound)")
	queueSize := flag.Int("queue-size", 300000, "crawl queue capacity per lane; URLs discovered past it are dropped")
	disableMediaDownload := flag.Bool("disable-media-download", false, "don't download embedded video/audio with yt-dlp")
	disableAdblock := flag.Bool("disable-adblock", false, "fetch known ad and tracker URLs instead of skipping them")
	disableBrowserFallback := flag.Bool("disable-browser-fallback", false, "don't open bot challenges in Chromium; challenged pages are archived as served")
	goalsFlag := flag.String("goals", "", "archive only what these goals need: comma-separated visual,textual,interactive,structural (default: everything); a YAML goals: field overrides it")
	enablePrefetchFiltering := flag.Bool("enable-prefetch-filtering", false, "with goals, skip unneeded resources before fetching them")
	enablePostparseFiltering := flag.Bool("enable-postparse-filtering", false, "with goals, also drop unneeded resources after parsing them, before they are written")
	goroutineDump := flag.String("goroutine-dump", "", "on SIGINT/SIGTERM, write every goroutine's stack to this file (and a heap profile to FILE.heap), to diagnose a hang")

	flag.Parse()

	if *seedsFile == "" {
		flag.Usage()
		os.Exit(2)
	}

	modules.AdblockEnabled = !*disableAdblock
	modules.PrefetchFilteringEnabled = *enablePrefetchFiltering
	modules.PostparseFilteringEnabled = *enablePostparseFiltering

	logDest, logFileHandle, prog, err := openLog(*logFile, *outDir)
	if err != nil {
		fatalf("log file: %v", err)
	}
	if logFileHandle != nil {
		defer logFileHandle.Close()
	}

	// A background writer means a worker pays only for a channel send, never
	// the write itself.
	stdoutWriter := modules.NewAsyncWriter(logDest, 1<<16)
	modules.Stdout = stdoutWriter
	defer stdoutWriter.Close()
	if prog != nil {
		// Library log lines (e.g. WARC writer errors) belong in the full log,
		// not on the progress display.
		log.SetOutput(stdoutWriter)
	}

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)

	defaultGoals := modules.ParseGoals(strings.Split(*goalsFlag, ","))

	job, err := modules.ReadCrawlJobFromYAML(*seedsFile, *maxDepth, defaultGoals)
	if err != nil {
		fatalf("reading %s: %v", *seedsFile, err)
	}
	// Set the crawl's identity before anything is fetched or the browser
	// fallback is built.
	modules.SetUserAgent(job.UserAgent)
	modules.SetAcceptLanguage(job.AcceptLanguage)
	fmt.Fprintf(modules.Stdout, "user agent: %s\n", modules.UserAgent)
	fmt.Fprintf(modules.Stdout, "accept language: %s\n", modules.AcceptLanguage)
	prog.begin(len(job.Seeds), job.TimeLimit)

	ctx, cancel := context.WithCancel(context.Background())
	if job.TimeLimit > 0 {
		ctx, cancel = context.WithTimeout(context.Background(), job.TimeLimit)
	}
	defer cancel()

	var seeds []string
	policyByURL := make(map[string]modules.CrawlPolicy)

	for _, seed := range job.Seeds {
		seeds = append(seeds, seed.URL)
		policyByURL[seed.URL] = seed.Policy
	}

	cookieJar := modules.NewBrowserCookieJar()

	client, err := modules.CreateWARCClient(cookieJar, *outDir)
	if err != nil {
		fatalf("creating WARC writer: %v", err)
	}
	// Once, because an interrupt's fallback exit may race main's deferred call.
	closeClient := sync.OnceFunc(client.Close)
	defer closeClient()

	cache := modules.NewMemoryFetchCache()

	// The archive ledger always exists: it is the single authority on which
	// WARC record holds each payload (later captures of the same bytes become
	// revisit records pointing at it), and the paths that write their own
	// records (HTTP/2, browser fallback) register with it. Only the gate,
	// which holds resource captures until post-parse filtering decides
	// whether to keep them, is conditional.
	archiveLedger := modules.NewArchiveLedger(archiveRetentionCapBytes)
	archiveLedger.OnError = func(err error) {
		fmt.Fprintf(modules.Stdout, "archive error: %v\n", err)
	}

	var archiveGating *modules.ArchiveGating
	if *enablePostparseFiltering {
		archiveGating = modules.NewArchiveGating(
			ctx,
			archiveLedger,
			client.BatchArchiver,
			client.TempDir,
			*workers,
		)
	}

	// Nil (an untyped interface) when disabled: challenged pages are then
	// archived as served, as when Chromium is missing.
	var browserFallback modules.BrowserClearanceProvider
	if !*disableBrowserFallback {
		playwright := modules.NewPlaywrightClearanceProvider(modules.UserAgent)
		playwright.OnUnavailable = func(err error) {
			fmt.Fprintf(os.Stderr, "leapfrog: browser fallback unavailable, so challenged pages are archived as served "+
				"(install Chromium as the README says, or pass --disable-browser-fallback): %v\n", err)
		}
		defer playwright.Close()
		browserFallback = playwright
	}

	fetcher := modules.NewFetcher(
		client.Client,
		cache,
		client.RevisitRecorder,
		client.RecordWriter,
		cookieJar,
		browserFallback,
	)

	fetcher.Ledger = archiveLedger
	fetcher.Gating = archiveGating
	fetcher.Context = ctx
	fetcher.Breaker = modules.NewHostBreaker(hostBackoffFailures, hostBackoffCooldown)
	// Pages holding a JS runtime (running, or waiting on scripts they
	// injected) are bounded at twice the pages running JS.
	fetcher.JSSlots = jsengine.NewExecutionSlots(*jsSlots, 2**jsSlots)
	// The script cache runs a page's external scripts on that page even when
	// another page fetched them first. See ScriptSourceCache.
	fetcher.ScriptSources = modules.NewScriptSourceCache(scriptCacheBytes)
	scriptSourceDir := ""
	if fetcher.ScriptSources != nil {
		// Next to the WARCs, and removed when the crawl ends: it holds a copy
		// of every script fetched.
		dir, err := os.MkdirTemp(outputDir(*outDir), "script-sources-")
		if err != nil {
			fatalf("script cache directory: %v", err)
		}
		scriptSourceDir = dir
		fetcher.ScriptSources.KeepOnDisk(dir)
		defer os.RemoveAll(dir)

		fetcher.SlowScripts = modules.NewSlowScripts()
		fetcher.ConsentScripts = modules.NewConsentScripts()
		fetcher.ScriptPrograms = jsengine.NewProgramCache(scriptCacheBytes)
	}

	fetcher.HTTP2Client = modules.NewHTTP2Client(cookieJar)

	if !*disableMediaDownload {
		fetcher.MediaDownloader = modules.NewYtDlpMediaDownloader()
	}

	jsErrorFile, err := os.OpenFile(
		filepath.Join(outputDir(*outDir), "js-errors.log"),
		os.O_APPEND|os.O_CREATE|os.O_WRONLY,
		0644,
	)
	if err != nil {
		fatalf("%v", err)
	}
	defer jsErrorFile.Close()

	jsErrorWriter := modules.NewAsyncWriter(jsErrorFile, 4096)
	defer jsErrorWriter.Close()

	jsErrorLogger := log.New(
		jsErrorWriter,
		"",
		log.Ldate|log.Ltime|log.Lmicroseconds,
	)

	// On an interrupt, cancel the crawl so main shuts down in order; if that
	// takes longer than signalShutdownGrace, flush what can be flushed and
	// exit from here.
	go func() {
		<-sigCh
		fmt.Fprintln(modules.Stdout, "\nreceived interrupt, flushing and exiting...")
		prog.printf("\ninterrupted; flushing WARCs and exiting...\n")
		if *goroutineDump != "" {
			// Written before anything starts shutting down, so it shows the
			// stuck state rather than the shutdown.
			if f, err := os.Create(*goroutineDump); err != nil {
				fmt.Fprintf(modules.Stdout, "goroutine dump: %v\n", err)
			} else {
				pprof.Lookup("goroutine").WriteTo(f, 2)
				f.Close()
			}
			// Also the heap as of the last GC.
			if f, err := os.Create(*goroutineDump + ".heap"); err == nil {
				pprof.Lookup("heap").WriteTo(f, 0)
				f.Close()
			}
		}
		cancel()

		time.Sleep(signalShutdownGrace)

		fmt.Fprintln(modules.Stdout, "shutdown did not finish in time, flushing what remains")
		flushArchive(archiveGating, archiveLedger, 4*time.Second)
		closeWithin(closeClient, 2*time.Second)
		jsErrorWriter.Close()
		stdoutWriter.Close()
		if scriptSourceDir != "" {
			os.RemoveAll(scriptSourceDir)
		}
		os.Exit(0)
	}()

	metadata := modules.FetchInitialPages(ctx, client.Client, seeds, *workers, cookieJar)

	for i := range metadata {
		if policy, ok := policyByURL[metadata[i].URL]; ok {
			metadata[i].Policy = policy
		} else {
			metadata[i].Policy = modules.BuildCrawlPolicy(
				metadata[i].URL,
				modules.ScopeConfig{},
				*maxDepth,
				defaultGoals,
			)
		}
	}
	crawlQueue := modules.NewCrawlQueue(ctx, *queueSize)
	crawlQueue.RestShare = restLaneShare
	crawlQueue.SpeculativeShare = speculativeLaneShare
	modules.StopRedirectsAtCrawledPages(fetcher, crawlQueue)
	markSeedSeen := func(page modules.PageMetadata) {
		if page.Error != nil {
			return
		}
		crawlQueue.MarkSeen(modules.CrawlTask{
			URL:    page.URL,
			Kind:   modules.TaskPage,
			Depth:  0,
			Policy: page.Policy,
		})
		if page.FinalURL != "" && page.FinalURL != page.URL {
			crawlQueue.MarkSeen(modules.CrawlTask{
				URL:    page.FinalURL,
				Kind:   modules.TaskPage,
				Depth:  0,
				Policy: page.Policy,
			})
		}
		// The redirect hops were fetched too. A later fetch of one need not
		// redirect the same way, and its capture would then replay as the seed.
		for _, hop := range page.RedirectHops {
			crawlQueue.MarkSeen(modules.CrawlTask{
				URL:    hop,
				Kind:   modules.TaskPage,
				Depth:  0,
				Policy: page.Policy,
			})
		}
	}

	// Seed the cache with the initial fetches, skipping non-cacheable content
	// (see modules.IsCacheableContentType). gowarc has already archived them.
	cacheSeed := func(page modules.PageMetadata) {
		if page.Error != nil || !modules.IsCacheableContentType(page.ContentType) {
			return
		}
		cacheKey := page.CacheKey
		if cacheKey == "" {
			cacheKey = modules.CacheKeyForGET(page.URL)
			page.CacheKey = cacheKey
		}

		// Archived: seeds are fetched ungated, so their records were
		// already written from inside the request.
		cache.Put(
			cacheKey,
			modules.CacheEntryFromMetadata(cacheKey, page.URL, page, true),
		)
	}

	printSeed := func(meta modules.PageMetadata) {
		prog.seed(meta)
		if meta.Error != nil {
			fmt.Fprintf(modules.Stdout, "ERR  %s %v\n", meta.URL, meta.Error)
			return
		}
		fmt.Fprintf(modules.Stdout,
			"OK   %s status=%s content_type=%q bytes=%d frameworks=%v scope_host=%s max_hops=%d\n",
			meta.URL,
			meta.Status,
			meta.ContentType,
			meta.BodyBytes,
			meta.Frameworks,
			meta.Policy.ScopeHost,
			meta.Policy.MaxHops,
		)
	}

	crawlSeedPage := func(page modules.BucketPage, frameworks []string) {
		pageURL := page.FinalURL
		if pageURL == "" {
			pageURL = page.URL
		}

		err := modules.CrawlSeed(
			pageURL,
			page.HTML,
			frameworks,
			0,
			crawlQueue,
			page.Policy,
			jsErrorLogger,
			fetcher,
		)
		if err != nil {
			fmt.Fprintf(modules.Stdout, "SEED CRAWL ERR  %s %v\n", page.URL, err)
		}
	}

	var ready []modules.PageMetadata
	var challenged, failed []int
	for i := range metadata {
		markSeedSeen(metadata[i])
		if metadata[i].Error != nil {
			failed = append(failed, i)
		}
		if metadata[i].Error == nil && modules.IsChallengeResponse(metadata[i]) {
			challenged = append(challenged, i)
			continue
		}
		cacheSeed(metadata[i])
		ready = append(ready, metadata[i])
	}

	workersWG := modules.StartCrawlWorkers(
		fetcher,
		crawlQueue,
		*workers,
		jsErrorLogger,
		ctx,
	)

	// Challenged seeds clear in parallel, each bounded by the provider's
	// timeout, and are crawled as they finish. CrawlSeed is safe to call
	// concurrently.
	var challengedWG sync.WaitGroup
	for _, i := range challenged {
		challengedWG.Add(1)

		go func(i int) {
			defer challengedWG.Done()

			task := modules.CrawlTask{
				URL:          metadata[i].URL,
				ParentURL:    metadata[i].URL,
				Kind:         modules.TaskPage,
				ResourceKind: modules.CandidatePage,
				Depth:        0,
				Policy:       metadata[i].Policy,
			}

			retry := modules.TryBrowserClearanceAndRetry(ctx, fetcher, task, metadata[i])
			retry.Policy = metadata[i].Policy

			// The retry may land on a different final URL than the
			// challenge did; that one is a seed too.
			markSeedSeen(retry)
			cacheSeed(retry)
			printSeed(retry)
			if retry.Error == nil {
				crawlSeedPage(modules.BucketPage{
					URL:      retry.URL,
					FinalURL: retry.FinalURL,
					HTML:     retry.HTML,
					Policy:   retry.Policy,
				}, retry.Frameworks)
			}
		}(i)
	}

	// Failed seeds are retried in the background, waiting each of
	// seedRetryDelays in turn; a retry that meets a bot challenge goes through
	// the browser fallback like the challenged seeds above.
	for _, i := range failed {
		challengedWG.Add(1)

		go func(i int) {
			defer challengedWG.Done()

			for attempt, delay := range seedRetryDelays {
				select {
				case <-ctx.Done():
					return
				case <-time.After(delay):
				}
				retry := modules.InitPageFetchNoCache(ctx, client.Client, metadata[i].URL, modules.CandidatePage, metadata[i].URL, cookieJar, nil)
				retry.Policy = metadata[i].Policy
				if retry.Error != nil {
					fmt.Fprintf(modules.Stdout, "SEED RETRY %d/%d ERR  %s %v\n", attempt+1, len(seedRetryDelays), retry.URL, retry.Error)
					continue
				}
				if modules.IsChallengeResponse(retry) {
					task := modules.CrawlTask{
						URL:          retry.URL,
						ParentURL:    retry.URL,
						Kind:         modules.TaskPage,
						ResourceKind: modules.CandidatePage,
						Policy:       retry.Policy,
					}
					retry = modules.TryBrowserClearanceAndRetry(ctx, fetcher, task, retry)
					retry.Policy = metadata[i].Policy
				}
				markSeedSeen(retry)
				cacheSeed(retry)
				fmt.Fprintf(modules.Stdout, "SEED RETRY %d/%d ", attempt+1, len(seedRetryDelays))
				printSeed(retry)
				if retry.Error == nil {
					crawlSeedPage(modules.BucketPage{
						URL:      retry.URL,
						FinalURL: retry.FinalURL,
						HTML:     retry.HTML,
						Policy:   retry.Policy,
					}, retry.Frameworks)
				}
				return
			}
		}(i)
	}

	fmt.Fprintf(modules.Stdout, "\nInitial page metadata (%d challenged seeds clearing and %d failed seeds retrying in the background):\n",
		len(challenged), len(failed))

	for _, meta := range ready {
		printSeed(meta)
	}
	for _, i := range failed {
		prog.seed(metadata[i])
	}
	prog.seedsPending(len(challenged), len(failed))
	prog.track(crawlQueue)

	buckets := modules.Bucketize(ready)

	fmt.Fprintf(modules.Stdout, "\nSeed buckets:\n")

	for i, bucket := range buckets {
		fmt.Fprintf(modules.Stdout,
			"Bucket %d: frameworks=%v pages=%d\n",
			i+1,
			bucket.Frameworks,
			len(bucket.Pages),
		)

		for _, page := range bucket.Pages {
			fmt.Fprintf(modules.Stdout,
				"  - %s html_bytes=%d scope_host=%s max_hops=%d\n",
				page.URL,
				len(page.HTML),
				page.Policy.ScopeHost,
				page.Policy.MaxHops,
			)
		}
	}

	fmt.Fprintf(modules.Stdout, "\nParsing seed pages and enqueueing discovered URLs:\n")

	for i, bucket := range buckets {
		fmt.Fprintf(modules.Stdout,
			"\nProcessing seed bucket %d: frameworks=%v pages=%d\n",
			i+1,
			bucket.Frameworks,
			len(bucket.Pages),
		)

		for _, page := range bucket.Pages {
			crawlSeedPage(page, bucket.Frameworks)
		}
	}

	// Every challenged or retried seed has to finish enqueueing before the
	// queue may close: WaitAndClose closes the jobs channel once nothing is
	// outstanding, and an Enqueue after that would send on a closed channel.
	challengedWG.Wait()

	crawlQueue.WaitAndClose()

	workersWG.Wait()

	// Page JS sessions run on their own goroutines and stop promptly past the
	// deadline, but one may still be finishing a real fetch through the WARC
	// client, which must not be closed under it.
	waitForPageSessions(10 * time.Second)
	fmt.Fprintf(modules.Stdout, "frontier lanes: %s\n", crawlQueue.LaneSummary())
	fmt.Fprintf(modules.Stdout, "host backoff: %s\n", fetcher.Breaker.Summary())

	// Settle every held record before the counters below are reported and the
	// WARC client closes. The gate goes first: the stragglers it releases
	// register with the ledger, which then writes anything still undecided.
	archiveGating.DrainPool()
	archiveLedger.FlushPending(true)

	reportArchiveCounters(archiveGating, archiveLedger)
	reportScriptFunnel()
	onDisk, diskBytes := fetcher.ScriptSources.OnDisk()
	fmt.Fprintf(modules.Stdout,
		"script cache:   served=%d awaited=%d missed=%d skipped_ad=%d skipped_slow=%d skipped_consent=%d holding=%d scripts, %.1f MB, compiled=%d on_disk=%d (%.1f MB, %d reads)\n",
		modules.ScriptStats.CacheServed.Load(),
		modules.ScriptStats.CacheAwaited.Load(),
		modules.ScriptStats.CacheMissed.Load(),
		modules.ScriptStats.SkippedAd.Load(),
		modules.ScriptStats.SkippedSlow.Load(),
		modules.ScriptStats.SkippedConsent.Load(),
		fetcher.ScriptSources.Len(),
		float64(fetcher.ScriptSources.Bytes())/(1<<20),
		fetcher.ScriptPrograms.Compiles(),
		onDisk,
		float64(diskBytes)/(1<<20),
		fetcher.ScriptSources.DiskReads(),
	)
	fmt.Fprintf(modules.Stdout,
		"script markup:  html=%d css=%d candidates=%d dropped=%d\n",
		modules.ScriptStats.MarkupHTML.Load(),
		modules.ScriptStats.MarkupCSS.Load(),
		modules.ScriptStats.MarkupCandidates.Load(),
		modules.ScriptStats.MarkupDropped.Load(),
	)
	fmt.Fprintf(modules.Stdout, "archive: %d later non-2xx captures of already-captured URLs not written\n", warc.ShadowingDropped())
	fmt.Fprintf(modules.Stdout, "redirects: %d page fetches stopped at a redirect to a page already crawled or queued\n", modules.RedirectsStopped())
	// Reads of properties the stub DOM doesn't define: Chrome APIs not yet
	// modelled (answered with a placeholder "phantom" object) and names Chrome
	// doesn't have (answered with undefined).
	chromeReads, otherReads := jsengine.UnmodelledReads.Totals()
	fmt.Fprintf(modules.Stdout, "unmodelled reads: chrome=%d (phantom) other=%d (undefined)\n", chromeReads, otherReads)
	for _, inChrome := range []bool{true, false} {
		var top []string
		for _, r := range jsengine.UnmodelledReads.Top(25, inChrome) {
			top = append(top, fmt.Sprintf("%s=%d", r.Name, r.Count))
		}
		fmt.Fprintf(modules.Stdout, "  top %s: %s\n", map[bool]string{true: "chrome", false: "other"}[inChrome], strings.Join(top, " "))
	}

	outcome := "Crawl complete."
	if ctx.Err() != nil {
		outcome = "Time limit reached, crawl stopped early."
	}
	fmt.Fprintf(modules.Stdout, "\n%s\n", outcome)
	prog.finish(outcome)
}

// waitForPageSessions waits up to timeout for page JS sessions to finish,
// then reports any still open.
func waitForPageSessions(timeout time.Duration) {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if live, _, _ := jsengine.SessionCounts(); live == 0 {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	live, _, running := jsengine.SessionCounts()
	fmt.Fprintf(modules.Stdout, "%d page JS sessions still open at shutdown (%d running)\n", live, running)
}

// seedRetryDelays are the waits before each retry of a seed whose first fetch
// failed. They grow, so a site that dropped the crawl's first burst of
// connections has time to recover.
var seedRetryDelays = []time.Duration{5 * time.Second, 20 * time.Second, 60 * time.Second}

// signalShutdownGrace is how long an interrupt waits for main's orderly
// shutdown before falling back to the best-effort exit.
const signalShutdownGrace = 8 * time.Second

// Tuning constants that are not exposed as flags.
const (
	// A host whose connections fail this many times in a row is set aside
	// for hostBackoffCooldown, so it cannot hold every worker on timeouts.
	hostBackoffFailures = 20
	hostBackoffCooldown = time.Minute

	// restLaneShare is the fraction of queue picks that take a page's
	// non-core resources ahead of further pages, so they still progress.
	restLaneShare = 0.1

	// speculativeLaneShare is the same for URLs read from scripts' text
	// (webpack chunks, URLs in bundles), which can number thousands per page:
	// they progress without delaying any page's stylesheets and images.
	speculativeLaneShare = 0.05

	// scriptCacheBytes bounds the in-memory source of fetched external
	// scripts (and, separately, their compiled programs); sources evicted
	// from memory are still read back from disk.
	scriptCacheBytes = 512 << 20

	// archiveRetentionCapBytes bounds the record payload held back while
	// post-parse filtering decides whether to keep it; past it the oldest
	// records are archived.
	archiveRetentionCapBytes = 2048 << 20
)

// outputDir is where WARCs and logs go: --out-dir, or the current directory.
func outputDir(outDir string) string {
	if outDir == "" {
		return "."
	}
	return outDir
}

// closeWithin runs closeFn, giving up after timeout. Only the fallback exit
// uses it, where a worker may still be mid-write, so a panic from closing is
// recovered.
func closeWithin(closeFn func(), timeout time.Duration) {
	done := make(chan struct{})

	go func() {
		defer close(done)
		defer func() {
			if r := recover(); r != nil {
				fmt.Fprintf(modules.Stdout, "WARC client close during shutdown: %v\n", r)
			}
		}()
		closeFn()
	}()

	select {
	case <-done:
	case <-time.After(timeout):
		fmt.Fprintln(modules.Stdout,
			"WARC client close timed out; the newest WARC may be left as .open")
	}
}

// flushArchive is the end-of-crawl flush for the fallback exit: it gives up
// after timeout rather than hang the exit.
func flushArchive(
	gating *modules.ArchiveGating,
	ledger *modules.ArchiveLedger,
	timeout time.Duration,
) {
	done := make(chan struct{})

	go func() {
		gating.DrainPool()
		ledger.FlushPending(true)
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(timeout):
		fmt.Fprintln(modules.Stdout,
			"archive flush timed out; records still held were not written")
	}
}

// reportArchiveCounters prints what the archive ledger and gate did over the
// run, next to the crawl summary.
func reportArchiveCounters(
	gating *modules.ArchiveGating,
	ledger *modules.ArchiveLedger,
) {
	counters := ledger.Counters()

	fmt.Fprintf(modules.Stdout,
		"\narchive ledger: kept=%d dropped=%d promoted=%d revisits_written=%d\n"+
			"                first_captures=%d revisits=%d duplicate_first_captures=%d\n"+
			"                adopted_external_referent=%d failed_open=%d late_resolves=%d\n"+
			"                errors=%d peak_retained_bytes=%d\n",
		counters.Kept,
		counters.Dropped,
		counters.Promoted,
		counters.RevisitsWritten,
		counters.FirstCaptures,
		counters.Revisits,
		counters.DuplicateFirstCaptures,
		counters.AdoptedExternalReferent,
		counters.FailedOpen,
		counters.LateResolves,
		counters.Errors,
		counters.PeakRetainedBytes,
	)

	if gating == nil {
		fmt.Fprintln(modules.Stdout,
			"archive gate:   off (no --enable-postparse-filtering)")
		return
	}

	gate := gating.Counters()

	fmt.Fprintf(modules.Stdout,
		"archive gate:   gated=%d hops_released=%d stragglers_released=%d\n"+
			"                final_batch_missing=%d unwrappable=%d errors=%d\n",
		gate.Gated,
		gate.HopsReleased,
		gate.StragglersReleased,
		gate.FinalBatchMissing,
		gate.Unwrappable,
		gate.Errors,
	)
}

// reportScriptFunnel prints how far scripts got through the JS engine, which
// bounds what a behaviour-based script filter could ever drop: a script that
// never runs leaves no evidence, and no evidence has to mean keep.
func reportScriptFunnel() {
	stats := &modules.ScriptStats

	fetched := stats.Fetched.Load()
	handed := stats.HandedForExecution.Load()
	executed := stats.Executed.Load()

	share := func(n int64) string {
		if fetched == 0 {
			return "n/a"
		}
		return fmt.Sprintf("%.1f%%", 100*float64(n)/float64(fetched))
	}

	fmt.Fprintf(modules.Stdout,
		"\nscript funnel:  fetched=%d handed=%d (%s) declined=%d\n"+
			"                executed=%d (%s of fetched) failed=%d inline_executed=%d\n"+
			"                pages_with_scripts=%d pages_nothing_executed=%d\n",
		fetched,
		handed,
		share(handed),
		stats.DeclinedByWorker.Load(),
		executed,
		share(executed),
		stats.Failed.Load(),
		stats.InlineExecuted.Load(),
		stats.PagesWithScripts.Load(),
		stats.PagesNothingExecuted.Load(),
	)

	totals := stats.SignalTotals()
	if len(totals) == 0 {
		fmt.Fprintln(modules.Stdout, "signals:        none observed")
		return
	}

	names := make([]string, 0, len(totals))
	for signal := range totals {
		names = append(names, string(signal))
	}
	sort.Strings(names)

	fmt.Fprint(modules.Stdout, "signals:       ")
	for _, name := range names {
		fmt.Fprintf(modules.Stdout, " %s=%d", name, totals[jsengine.Signal(name)])
	}
	fmt.Fprintln(modules.Stdout)
}

// fatalf reports an error on stderr, where it is seen even when the full log
// goes to a file, and exits.
func fatalf(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "leapfrog: "+format+"\n", args...)
	os.Exit(1)
}
