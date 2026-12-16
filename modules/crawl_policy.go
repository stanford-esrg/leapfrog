package modules

import (
	"net/url"
	"strings"
)

// ScopeConfig is the subset of a Brozzler scope leapfrog honours. Other keys
// (accepts, blocks, max_hops_off, ...) are ignored: pages never leave the
// seed's host.
type ScopeConfig struct {
	MaxHops *int `yaml:"max_hops"`
}

// CrawlPolicy is a seed's scope and goals, carried by every task descended
// from that seed.
type CrawlPolicy struct {
	// ScopeHost is the seed's host as HostOf returns it.
	ScopeHost string

	// MaxHops is how many links away from the seed a page may be.
	MaxHops int

	// Pages must stay on the seed host; resources may be cross-origin if
	// referenced by an in-scope page.
	AllowSameHostPages        bool
	AllowCrossOriginResources bool

	// Goals are the seed's archival-fidelity goals (see goals.go); empty
	// means no goal-based filtering.
	Goals GoalSet
}

// MergeScope combines a job's top-level scope with a seed's; settings the
// seed sets win.
func MergeScope(top ScopeConfig, seed ScopeConfig) ScopeConfig {
	merged := ScopeConfig{}

	if seed.MaxHops != nil {
		merged.MaxHops = seed.MaxHops
	} else {
		merged.MaxHops = top.MaxHops
	}

	return merged
}

// BuildCrawlPolicy builds seedURL's policy. MaxHops comes from scope, else
// fallbackMaxHops (2 if negative).
func BuildCrawlPolicy(seedURL string, scope ScopeConfig, fallbackMaxHops int, goals GoalSet) CrawlPolicy {
	if fallbackMaxHops < 0 {
		fallbackMaxHops = 2
	}

	maxHops := fallbackMaxHops
	if scope.MaxHops != nil {
		maxHops = *scope.MaxHops
	}

	return CrawlPolicy{
		ScopeHost: HostOf(seedURL),

		MaxHops: maxHops,

		AllowSameHostPages:        true,
		AllowCrossOriginResources: true,

		Goals: goals,
	}
}

// AllowsPage reports whether a page at candidateURL may be crawled at depth
// nextDepth: within MaxHops and on the seed's host.
func (p CrawlPolicy) AllowsPage(candidateURL string, nextDepth int) bool {
	if nextDepth > p.MaxHops {
		return false
	}

	if p.AllowSameHostPages {
		return HostOf(candidateURL) == p.ScopeHost
	}

	return false
}

// AllowsResource reports whether a resource may be fetched: with
// AllowCrossOriginResources, any non-empty URL on any host.
func (p CrawlPolicy) AllowsResource(candidateURL string) bool {
	if candidateURL == "" {
		return false
	}

	return p.AllowCrossOriginResources
}

// HostOf returns rawURL's lowercased hostname without a leading "www.", so a
// www seed and links to its bare apex domain count as the same site.
func HostOf(rawURL string) string {
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return ""
	}

	return strings.TrimPrefix(strings.ToLower(parsed.Hostname()), "www.")
}
