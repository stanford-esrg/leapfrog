package modules

import (
	"embed"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
)

// Lookup over an embedded snapshot of Ghostery's trackerdb, an open database
// that maps domains to a tracker, a category and the company operating it.
// This is the data layer only; adblock.go holds the policy. Two properties
// matter:
//
//	categories   trackerdb lists CDNs and hosts (gstatic.com, for example)
//	             as well as ad exchanges, so membership alone must never
//	             mean blocking.
//	parent walk  many entries are subdomains (a.admob.com), so a host is
//	             matched exactly first, then against each parent.
//
// Embedded so the binary has no runtime file dependency, and never fetched
// mid-crawl so crawls stay reproducible.

//go:embed assets/trackerdb.json
var trackerdbAsset embed.FS

// advertisingCategories are trackerdb's categories for ad delivery.
var advertisingCategories = map[string]bool{
	"advertising":   true,
	"pornvertising": true,
}

// analyticsCategories are trackerdb's categories for measurement.
var analyticsCategories = map[string]bool{
	"site_analytics": true,
}

// Listed but never to be dropped: `hosting` is CDNs and image hosts,
// `audio_video_player` the media itself, `consent` a visible dialog,
// `utilities` tag managers and polyfills.
var infrastructureCategories = map[string]bool{
	"hosting":            true,
	"audio_video_player": true,
	"consent":            true,
	"utilities":          true,
	"extensions":         true,
}

// trackerEntry is one domain's row: trackerdb's tracker id, category and
// company id (for example "doubleclick", "advertising", "google").
type trackerEntry struct {
	Tracker  string
	Category string
	Company  string
}

type trackerTable struct {
	domains map[string]trackerEntry // keyed by domain
	meta    map[string]any          // the snapshot's provenance (release, upstream)
	counts  map[string]int          // entries per category
}

var (
	trackerdbOnce  sync.Once
	trackerdbTable *trackerTable
	trackerdbErr   error
)

// trackerdbLoad parses the embedded asset once. Callers treat an error as
// "no data" and fall through to the pattern rules.
func trackerdbLoad() (*trackerTable, error) {
	trackerdbOnce.Do(func() {
		raw, err := trackerdbAsset.ReadFile("assets/trackerdb.json")
		if err != nil {
			trackerdbErr = fmt.Errorf("trackerdb asset unreadable: %w", err)
			return
		}

		var parsed struct {
			Domains map[string][]string `json:"domains"`
			Meta    map[string]any      `json:"meta"`
			Counts  map[string]int      `json:"counts"`
		}
		if err := json.Unmarshal(raw, &parsed); err != nil {
			trackerdbErr = fmt.Errorf("trackerdb asset unparseable: %w", err)
			return
		}

		table := &trackerTable{
			domains: make(map[string]trackerEntry, len(parsed.Domains)),
			meta:    parsed.Meta,
			counts:  parsed.Counts,
		}
		for domain, fields := range parsed.Domains {
			entry := trackerEntry{}
			if len(fields) > 0 {
				entry.Tracker = fields[0]
			}
			if len(fields) > 1 {
				entry.Category = fields[1]
			}
			if len(fields) > 2 {
				entry.Company = fields[2]
			}
			table.domains[domain] = entry
		}
		trackerdbTable = table
	})

	return trackerdbTable, trackerdbErr
}

// parentDomains returns host and then each parent, never the last label, so
// a single-label entry such as "com" can never match.
func parentDomains(host string) []string {
	host = strings.ToLower(strings.Trim(strings.TrimSpace(host), "."))
	if host == "" {
		return nil
	}

	labels := strings.Split(host, ".")
	if len(labels) < 2 {
		return nil
	}

	out := make([]string, 0, len(labels)-1)
	for i := 0; i < len(labels)-1; i++ {
		out = append(out, strings.Join(labels[i:], "."))
	}
	return out
}

// trackerLookup returns the most specific entry matching host, so a listed
// subdomain is not overridden by a differently categorised parent.
func trackerLookup(host string) (trackerEntry, bool) {
	table, err := trackerdbLoad()
	if err != nil || table == nil {
		return trackerEntry{}, false
	}

	for _, candidate := range parentDomains(host) {
		if entry, ok := table.domains[candidate]; ok {
			return entry, true
		}
	}
	return trackerEntry{}, false
}

// trackerCategoryOf returns host's trackerdb category, or "" if unlisted.
func trackerCategoryOf(host string) string {
	entry, ok := trackerLookup(host)
	if !ok {
		return ""
	}
	return entry.Category
}

// trackerCompanyOf returns the trackerdb company that operates host, which
// distinguishes a publisher's own CDN on another domain from a third party.
func trackerCompanyOf(host string) string {
	entry, ok := trackerLookup(host)
	if !ok {
		return ""
	}
	return entry.Company
}

// trackerSameCompany is true only when both hosts resolve and agree. An
// unlisted host is nobody's sibling.
func trackerSameCompany(host string, otherHost string) bool {
	company := trackerCompanyOf(host)
	return company != "" && company == trackerCompanyOf(otherHost)
}

// trackerIsCategory reports whether host is listed under one of categories.
func trackerIsCategory(host string, categories map[string]bool) bool {
	category := trackerCategoryOf(host)
	return category != "" && categories[category]
}
