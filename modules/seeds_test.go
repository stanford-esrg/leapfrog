package modules

import (
	"os"
	"path/filepath"
	"testing"
)

// Brozzler job files carry keys leapfrog does not use; they must still parse,
// with the keys leapfrog does use taking effect.
func TestBrozzlerStyleJobWithIgnoredKeysParses(t *testing.T) {
	path := filepath.Join(t.TempDir(), "job.yaml")
	yaml := `id: t
time_limit: 60
ignore_robots: true
warcprox_meta:
  stats: {buckets: [x]}
scope:
  max_hops: 2
  max_hops_off: 0
  accepts:
    - domain: example.com
  blocks:
    - substring: /logout
seeds:
  - url: https://example.com
    category: News
    username: u
    password: p
    user_agent: Other/1.0
    ignore_robots: true
    metadata: {k: v}
    warcprox_meta: {k: v}
  - url: https://example.org
    scope:
      max_hops: 1
`
	if err := os.WriteFile(path, []byte(yaml), 0o644); err != nil {
		t.Fatal(err)
	}
	job, err := ReadCrawlJobFromYAML(path, 5, nil)
	if err != nil {
		t.Fatalf("ReadCrawlJobFromYAML: %v", err)
	}
	if len(job.Seeds) != 2 {
		t.Fatalf("got %d seeds, want 2", len(job.Seeds))
	}
	if got := job.Seeds[0].Policy.MaxHops; got != 2 {
		t.Errorf("top-level max_hops: got %d, want 2", got)
	}
	if got := job.Seeds[1].Policy.MaxHops; got != 1 {
		t.Errorf("per-seed max_hops: got %d, want 1", got)
	}
	if job.TimeLimit.Seconds() != 60 {
		t.Errorf("time_limit: got %v, want 60s", job.TimeLimit)
	}
}
