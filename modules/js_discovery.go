package modules

import (
	"fmt"
	"leapfrog/modules/jsengine"
	"strings"
)

// enqueueJSDiscoveredURL routes one URL produced by the page's scripts.
// Non-media resources go in the frontier's first lane (see lane in
// frontier.go) while *priorityLeft slots last (nil: never), as in
// routePageCandidates.
func enqueueJSDiscoveredURL(
	discovered jsengine.DiscoveredURL,
	parentURL string,
	depth int,
	queue *CrawlQueue,
	policy CrawlPolicy,
	priorityLeft *int,
) {
	decision := DecideJSFetch(discovered.API, discovered.URL)

	switch decision {
	case DecisionFetchResource:
		// The kind must be set: an empty ResourceKind is fetched as a page,
		// with navigation headers and no archival decision (see
		// ArchiveGating), so post-parse filtering could not judge it.
		kind := inferCandidateKind(discovered.URL)
		candidate := FetchCandidate{
			URL:          discovered.URL,
			Kind:         kind,
			Source:       "js:" + discovered.API,
			InitiatorURL: parentURL,
			Depth:        depth,
		}
		if keep, reason := ShouldFetchResource(candidate, policy.Goals); !keep {
			fmt.Fprintf(Stdout, "prefetch-filtered kind=%s reason=%s url=%s\n",
				kind, reason, discovered.URL)
			return
		}

		if policy.AllowsResource(discovered.URL) {
			// Speculative URLs (read from a script's text) never take a page's
			// first-lane slots; they have their own lane (see laneSpeculative).
			priority := priorityLeft != nil && *priorityLeft > 0 && kind != CandidateMedia &&
				!isSpeculativeSource(candidate.Source)
			ok := queue.Enqueue(CrawlTask{
				URL:            discovered.URL,
				ParentURL:      parentURL,
				Kind:           TaskResource,
				ResourceKind:   kind,
				DiscoveredKind: kind,
				Source:         candidate.Source,
				Depth:          depth,
				Policy:         policy,
				Priority:       priority,
			})

			if ok {
				if priority {
					*priorityLeft--
				}
				fmt.Fprintf(Stdout, "JS QUEUE RESOURCE api=%s url=%s\n", discovered.API, discovered.URL)
			}
		}

	case DecisionCrawlPage:
		nextDepth := depth + 1
		if policy.AllowsPage(discovered.URL, nextDepth) {
			// DiscoveredKind is left unset so goalFilterKind never filters it.
			ok := queue.Enqueue(CrawlTask{
				URL:          discovered.URL,
				ParentURL:    parentURL,
				Kind:         TaskPage,
				ResourceKind: CandidatePage,
				Source:       "js:" + discovered.API,
				Depth:        nextDepth,
				Policy:       policy,
			})

			if ok {
				fmt.Fprintf(Stdout, "JS QUEUE PAGE api=%s url=%s\n", discovered.API, discovered.URL)
			}
		}

	case DecisionSkip:
		return
	}
}

// DecideJSFetch routes a JS-discovered URL to skip, fetch or crawl based on the
// API that produced it. Filtering is applied by the caller.
func DecideJSFetch(api string, rawURL string) FetchDecision {
	switch api {
	case "location",
		"location.href",
		"location.assign",
		"location.replace",
		"document.location",
		"element.a.href":
		return DecisionCrawlPage

	case "static-scan":
		// URL-like strings scraped from a script's text. Only clear
		// subresources are kept; the rest are mostly page links from embedded
		// JSON, which as resources would bypass the hop limit (MaxHops).
		// ("webpack-chunk" URLs are chunk files by construction and take the
		// default.)
		switch inferCandidateKind(rawURL) {
		case CandidateScript, CandidateStylesheet, CandidateImage, CandidateFont,
			CandidateMedia, CandidateSubtitle:
			return DecisionFetchResource
		default:
			return DecisionSkip
		}

	default:
		return DecisionFetchResource
	}
}

// IsJavaScriptContentType reports whether a Content-Type names JavaScript
// (text/javascript, application/x-javascript, application/ecmascript and
// the like).
func IsJavaScriptContentType(contentType string) bool {
	contentType = strings.ToLower(contentType)
	return strings.Contains(contentType, "javascript") ||
		strings.Contains(contentType, "ecmascript")
}
