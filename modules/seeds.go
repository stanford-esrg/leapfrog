package modules

import (
	"fmt"
	"os"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// JobYAML is a crawl job file as written. It follows Brozzler's job-file
// layout (id, time_limit, scope, seeds), plus leapfrog-specific keys such as
// goals; keys leapfrog does not use are ignored.
type JobYAML struct {
	ID        string      `yaml:"id"`
	Scope     ScopeConfig `yaml:"scope"`
	Goals     []string    `yaml:"goals"`
	Seeds     []SeedYAML  `yaml:"seeds"`
	TimeLimit int         `yaml:"time_limit"` // in seconds; 0 means unlimited

	// UserAgent is the crawl's identity (see SetUserAgent). There is no
	// per-seed user agent: cookies a challenge clears are bound to one
	// identity.
	UserAgent string `yaml:"user_agent"`

	// AcceptLanguage is the crawl's language preference (see
	// SetAcceptLanguage).
	AcceptLanguage string `yaml:"accept_language"`
}

// SeedYAML is one seed in a job file. Its scope and goals override the
// job's. Other Brozzler seed keys (username, password, user_agent,
// ignore_robots, metadata, warcprox_meta, ...) are ignored.
type SeedYAML struct {
	URL   string      `yaml:"url"`
	Scope ScopeConfig `yaml:"scope"`
	Goals []string    `yaml:"goals"`
}

// CrawlJob is a parsed job file, with each seed's policy resolved.
type CrawlJob struct {
	ID        string
	Seeds     []CrawlSeedSpec
	Raw       JobYAML // the file as read
	TimeLimit time.Duration
	UserAgent string // "" means DefaultUserAgent

	AcceptLanguage string // "" leaves the default (ChromeAcceptLanguage)
}

// CrawlSeedSpec is a sanitized seed URL and the policy its crawl follows.
type CrawlSeedSpec struct {
	URL    string
	Policy CrawlPolicy
}

// MergeGoals returns seed's goal-token list if it specified one, else
// top's -- mirroring MergeScope's MaxHops precedence (seed wins if set).
func MergeGoals(top []string, seed []string) []string {
	if len(seed) > 0 {
		return seed
	}
	return top
}

// ReadCrawlJobFromYAML reads and validates a job file. fallbackMaxHops applies
// to seeds whose scope sets no max_hops at either level, and defaultGoals to
// seeds with no goals at either level.
func ReadCrawlJobFromYAML(filePath string, fallbackMaxHops int, defaultGoals GoalSet) (*CrawlJob, error) {
	data, err := os.ReadFile(filePath)
	if err != nil {
		return nil, err
	}

	var raw JobYAML
	if err := yaml.Unmarshal(data, &raw); err != nil {
		return nil, err
	}

	if len(raw.Seeds) == 0 {
		return nil, fmt.Errorf("no seeds found in YAML")
	}

	job := &CrawlJob{
		ID:        raw.ID,
		Raw:       raw,
		TimeLimit: time.Duration(raw.TimeLimit) * time.Second,
		UserAgent: strings.TrimSpace(raw.UserAgent),

		AcceptLanguage: strings.TrimSpace(raw.AcceptLanguage),
	}

	for i, seed := range raw.Seeds {
		if seed.URL == "" {
			return nil, fmt.Errorf("seed %d is missing url", i)
		}

		sanitized, err := SanitizeSeedURL(seed.URL)
		if err != nil {
			return nil, fmt.Errorf("invalid seed %d %q: %w", i, seed.URL, err)
		}

		scope := MergeScope(raw.Scope, seed.Scope)

		goals := defaultGoals
		if goalTokens := MergeGoals(raw.Goals, seed.Goals); len(goalTokens) > 0 {
			goals = ParseGoals(goalTokens)
		}

		policy := BuildCrawlPolicy(sanitized, scope, fallbackMaxHops, goals)

		job.Seeds = append(job.Seeds, CrawlSeedSpec{
			URL:    sanitized,
			Policy: policy,
		})
	}

	return job, nil
}
