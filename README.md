# Leapfrog

[![tests](https://github.com/stanford-esrg/leapfrog/actions/workflows/test.yml/badge.svg)](https://github.com/stanford-esrg/leapfrog/actions/workflows/test.yml)

Leapfrog is a browserless web archiver. It captures dynamic pages, including the resources their JavaScript loads, without running a browser for each page. It is the system described in the NSDI '27 paper *Leapfrog: Rethinking Web Archiving for Scale* (see [Citation](#citation)).

It treats archiving as a resource-discovery problem:
- **Static parsing.** It parses each page's HTML and CSS for every resource they reference.
- **Lightweight JavaScript.** It runs the page's scripts in an embedded engine ([goja](https://github.com/dop251/goja)). The engine models only the browser APIs through which scripts reveal more URLs (`fetch`, XHR, dynamically inserted elements, and so on), against a stub DOM; nothing is rendered.
- **Browser only when needed.** A real browser (Chromium) is used only when a site answers with a bot challenge.
- **Archival goals.** You can say what the archive is for: visual, textual, interactive or structural fidelity. Leapfrog then skips resources those goals don't need.
- **Standard output.** Captures are written as standard WARC files, which any WARC replay tool, such as pywb, can serve.

> [!WARNING]
> **Read before running.** Leapfrog is a crawler for the live web. Running it:
> - **Sends many requests to third-party websites.** The smoke test fetches about 10,000 URLs from 4 sites; the paper's configuration fetches hundreds of thousands from 100 sites with 5,000 concurrent workers. Sites may rate-limit or block your IP address.
> - **Runs those sites' JavaScript outside a browser.** Scripts can't touch your files, but they choose which URLs Leapfrog fetches, so in principle a page could point it at a service on your local network. This is unlikely to matter on an ordinary machine; on one with sensitive internal services, run Leapfrog behind a firewall.

## Getting started (about 30 minutes)

These steps build Leapfrog, run its tests and archive four websites, which checks every component in a few minutes.

### 1. Requirements

- Linux or macOS. Tested on Ubuntu 22.04.
- **Go 1.25.4 or newer** ([install](https://go.dev/doc/install)). With an older Go (1.21+), `go build` downloads the required toolchain automatically. The first build needs network access to fetch Go modules.
- **Optional:** Chromium for Playwright, for sites that serve bot challenges. Without it the crawl still runs: Leapfrog warns once and archives challenged pages as the challenge page (as `--disable-browser-fallback` does). Install it from this directory:
  ```sh
  go run github.com/mxschmitt/playwright-go/cmd/playwright install --with-deps chromium
  ```
  `--with-deps` also installs Chromium's system libraries and needs root. Drop it if they are already present.
- **Optional:** [pywb](https://github.com/webrecorder/pywb), to browse what was archived (needs Python 3.9 or later):
  ```sh
  python3 -m venv .pywb-venv && .pywb-venv/bin/pip install pywb==2.11.1
  ```
- Embedded video and audio are downloaded with yt-dlp, which Leapfrog fetches by itself on first use. `--disable-media-download` turns this off.

### 2. Build and test (about 2 minutes)

```sh
go build -o leapfrog ./main
go test ./...
```

Both packages with tests should print `ok`.

### 3. Archive four sites (about 2 minutes)

`examples/smoke.yaml` crawls four sites, following one link hop from each homepage, and stops after five minutes at most. It uses the same flags as the paper's evaluation:

```sh
GOMEMLIMIT=40GiB ./leapfrog --seeds examples/smoke.yaml --out-dir out \
    --disable-media-download --disable-adblock
```

On a machine with less memory, lower `GOMEMLIMIT` and `--js-slots` (see [Memory](#memory)).

The terminal shows each seed's result, then a progress line every 10 seconds, for example:

```
leapfrog: 4 seed(s), time limit 5m0s
full log: out/leapfrog-20261216T214731Z.log

OK   https://en.wikipedia.org/wiki/Web_archiving  200 OK, 242.2 KB
OK   https://ilfattoquotidiano.it/  200 OK, 989.8 KB
OK   https://iltalehti.fi/  200 OK, 342.6 KB
OK   https://ekstrabladet.dk/  200 OK, 754.2 KB

[00:13] pages 326 · resources 1,806 · queued 2,128 · WARC 77.5 MB
[00:23] pages 634 · resources 3,862 · queued 3,471 · WARC 214.0 MB
[00:33] pages 889 · resources 5,783 · queued 2,871 · WARC 307.1 MB
[00:43] pages 889 · resources 8,801 · queued 0 · WARC 566.7 MB
[01:28] pages 889 · resources 9,069 · queued 0 · WARC 591.4 MB

Crawl complete.
```

`out/` then contains:

| File | Contents |
|---|---|
| `LEAPFROG-*.warc.gz` | The captures. |
| `LEAPFROG-REVISIT-*.warc.gz` | Revisit records for content already captured. |
| `leapfrog-<time>.log` | The full log, one line per fetch. |
| `js-errors.log` | Errors from page scripts. |
| `tmp/` | Scratch space for records being written; empty once the crawl ends. |

To count what was archived:

```sh
go run ./scripts/count --seeds examples/smoke.yaml out
```

**Expected results:** on 4 cores of our machine the crawl finished on its own ("Crawl complete.") in about a minute and a half, with all four seeds OK and a peak of about 6.5 GB RSS, and `scripts/count` reported about 900 pages, 8,500 resources and 620 MB of WARCs. The resource count is lower when Wikipedia rate-limits image requests (`status=429` in the full log). Live sites change, so expect numbers near these rather than exact matches. `js-errors.log` normally has about 200 lines: errors that page scripts raised in Leapfrog's engine, for example when a script ran out of time or a consent banner's code was skipped. They don't stop the crawl.

### 4. Browse the archive

Run the following, then open the URL it prints:

```sh
scripts/replay.sh out
```

The archived pages should look like the live ones.

## Detailed instructions

### Relation to the paper

This repository contains the archiver described in Section 4 of the paper, along with the crawl configuration from Section 5:

- **Every component Section 4 describes is here:**

  | Section 4 component | Where |
  |---|---|
  | Crawl loop, shared queue, worker pool | `modules/crawl.go`, `modules/crawl_workers.go`, `modules/frontier.go` |
  | Static parsing of HTML and CSS | `modules/html_parser.go`, `modules/css_parser.go` |
  | JavaScript execution environment (§4.2): goja with a browser shim, modeled resource APIs, no-ops and the permissive fallback, grammar rewrites, executing scripts only up to the last resource-revealing one | `modules/jsengine/` (`stubs.go`, `session.go`) |
  | Browser fallback (§4.3) | `modules/browser_fallback.go` |
  | Caching and deduplication (§4.4): frontier, post-fetch hash (REVISIT records) and pre-fetch cache keyed by version-stripped file name with a `HEAD` check | `modules/frontier.go`, `third_party/gowarc`, `modules/similarity.go`, `modules/cache.go`, `modules/fetcher.go` |
  | Resource necessity filters (§4.5): pre-fetch (TrackerDB, resource type) and post-parse (script actions) | `modules/filtering.go`, `modules/goals.go`, `modules/trackerdb.go`, `modules/jsengine/necessity.go` |
  | WARC output | `third_party/gowarc` |

- **It produces WARCs that standard replay tools serve**, which `scripts/replay.sh` shows with pywb.
- **Section 5's measurements of Leapfrog can be repeated** with the paper's job and flags ([below](#the-papers-configuration)): pages and resources archived in 15 minutes, and the stored bytes saved by goal-based filtering. `scripts/count` counts pages and resources from the WARCs.

Expect numbers near ours rather than exact matches: the sites are live and change daily, and the results depend on the machine and its network.

### Configuring a crawl

A crawl is described by a YAML file in [Brozzler](https://github.com/internetarchive/brozzler)'s job format. Leapfrog reads these keys and ignores any others:

| Key | Meaning |
|---|---|
| `seeds` | List of `- url: ...` entries; each may override `scope` and `goals`. |
| `time_limit` | Seconds before the crawl stops. 0 or unset means no limit. |
| `scope.max_hops` | Link hops to follow from each seed. Pages stay on the seed's host (ignoring `www.`); resources may come from any host. |
| `user_agent` | The crawl's User-Agent, used for HTTP requests, the browser fallback and `navigator.userAgent`. Default: `Leapfrog/1.0`. Many sites challenge non-browser user agents. The examples use a Chrome string, as the paper did. |
| `accept_language` | Default: `en-US,en;q=0.9`. |
| `goals` | Same as `--goals`, for the whole job or one seed. |

Flags:

| Flag | Default | |
|---|---|---|
| `--seeds FILE` | required | The crawl job. |
| `--out-dir DIR` | `.` | Where WARCs and logs go. |
| `--log-file FILE` | see below | Full log destination. |
| `--workers N` | 100 | Concurrent fetches. |
| `--max-depth N` | 1 | Link hops for seeds whose job sets no `max_hops`. |
| `--js-slots N` | 2 × CPUs | Pages running JavaScript at once. This bounds JavaScript's CPU and memory use. |
| `--queue-size N` | 300000 | Queue capacity; URLs discovered past it are dropped. |
| `--goals LIST` | all | Comma-separated `visual,textual,interactive,structural`: archive only what these need. |
| `--enable-prefetch-filtering` | off | With goals, skip unneeded resources before fetching them. |
| `--enable-postparse-filtering` | off | With goals, also drop unneeded resources after parsing them. |
| `--disable-adblock` | off | Fetch known ad and tracker URLs instead of skipping them. |
| `--disable-browser-fallback` | off | Don't open bot challenges in Chromium; archive challenged pages as served. |
| `--disable-media-download` | off | Don't download embedded video and audio. |
| `--goroutine-dump FILE` | none | On SIGINT/SIGTERM, write every goroutine's stack, to diagnose a hang. |

When stdout is a terminal, the full log goes to `<out-dir>/leapfrog-<time>.log` and the terminal shows progress. When stdout is redirected, the full log goes to stdout. `--log-file` always sends it to that file.

`LEAPFROG_DNS_SERVERS` (for example `1.1.1.1,8.8.8.8`) overrides the system's DNS resolvers.

Leapfrog does not yet honor `robots.txt`; support is in progress. Until then, crawl responsibly.

### Memory

Leapfrog has no memory flag of its own. Two settings control how much it uses:

- **`GOMEMLIMIT`** is an environment variable, for example `GOMEMLIMIT=40GiB`; use `GiB` or `MiB`, not `GB`. It is Go's soft limit on the heap: Go collects garbage harder as the heap nears it.
  - The heap can still go a few GB past it.
  - It does not cover Chromium (the browser fallback) or yt-dlp, which run as separate processes.
- **`--js-slots`** sets how many pages run JavaScript at once (default: 2 × CPUs). Page JavaScript is most of Leapfrog's memory, so lowering this cuts memory at the cost of JavaScript throughput.

For a hard cap, run Leapfrog under a cgroup limit, for example `systemd-run --user -p MemoryMax=16G ./leapfrog ...`. The kernel kills it if it reaches the cap.

### Scripts

| Script | What it does |
|---|---|
| `scripts/replay.sh DIR` | Indexes the WARCs in `DIR` into a pywb collection and serves it at `http://localhost:8080/leapfrog/<url>`. |
| `go run ./scripts/count --seeds JOB DIR` | Counts the pages and resources a crawl archived, from the WARCs in `DIR`, with rates per second and the WARC bytes per page. A page is a distinct URL on a seed's site (its host, ignoring `www.`) with a successful HTML response. A resource is any other distinct URL with a successful response, from any host. URLs stored only as revisit records are counted separately. |

### Goal-based filtering, on the smoke job (about 5 minutes)

Archival goals (Section 4.5) make Leapfrog skip what an archive doesn't need. A textual-only archive of the smoke job:

```sh
mkdir -p out-textual
GOMEMLIMIT=40GiB ./leapfrog --seeds examples/smoke.yaml --out-dir out-textual \
    --disable-media-download --disable-adblock \
    --goals textual --enable-prefetch-filtering --enable-postparse-filtering > out-textual/leapfrog.log
go run ./scripts/count --seeds examples/smoke.yaml out-textual
```

**Expected results:** ours archived about as many pages as the unfiltered crawl (870) but only 410 resources, in 64 MB of WARCs: 74 KB per page, against about 690 KB per page unfiltered. `scripts/replay.sh out-textual` shows the pages' text without most of their images and styling.

### The paper's configuration

`examples/paper.yaml` is the crawl job from the paper's evaluation (Section 5): 100 sites, 15 minutes, two link hops (one for the video and social-media sites). It needs a large machine (the paper used 40 cores and 128 GB), runs for 15 minutes and writes tens of GB of WARCs and a multi-GB log:

```sh
mkdir -p out-paper
GOMEMLIMIT=33GiB ./leapfrog --seeds examples/paper.yaml --out-dir out-paper \
    --workers 5000 --disable-media-download --disable-adblock > out-paper/leapfrog.log
```

To count what the crawl archived (Sections 5.2 and 5.3):

```sh
go run ./scripts/count --seeds examples/paper.yaml out-paper
```

(See [Scripts](#scripts) for how pages and resources are counted.)

**Expected results:** on our machine (96 cores, Intel Xeon Skylake, 251 GB of RAM), with a 33 GiB memory limit, Leapfrog archived about 125,000 pages (139 per second) and 448,000 resources in 35 GB of WARCs (278 KB per page).

**Goal-based filtering (Section 5.6).** Run the job again with goals and both filters, for example a textual-only archive:

```sh
mkdir -p out-paper-textual
GOMEMLIMIT=33GiB ./leapfrog --seeds examples/paper.yaml --out-dir out-paper-textual \
    --workers 5000 --disable-media-download --disable-adblock \
    --goals textual --enable-prefetch-filtering --enable-postparse-filtering > out-paper-textual/leapfrog.log
```

Then compare `scripts/count`'s KB per page with the unfiltered run's. Compare per page, not in total: the filtered crawl spends less per page, so in the same 15 minutes it reaches more pages.

**Expected results:** our textual-only run archived about 144,000 pages and 26,000 resources in 11 GB of WARCs: 78 KB per page, against 278 KB per page unfiltered, or 72% less.

## Citation

```bibtex
@inproceedings{habib2027leapfrog,
  title={Leapfrog: Rethinking Web Archiving for Scale},
  author={Habib, Rumaisa and Balachandran, Balaji and Demir, Nurullah and Durumeric, Zakir},
  booktitle={Proceedings of the USENIX Symposium on Networked Systems Design and Implementation},
  year={2027}
}
```

## License

Apache License 2.0; see [LICENSE](LICENSE). Bundled third-party code and data keep their own licenses; see [NOTICE](NOTICE). In particular, the embedded tracker list is CC BY-NC-SA 4.0.
