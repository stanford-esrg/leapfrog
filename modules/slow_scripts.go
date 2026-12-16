package modules

import "sync"

// SlowScripts records external scripts that repeatedly exceed their time
// budget, so later pages stop running them from the script cache. URLs are
// keyed the way the crawl queue keys them (see scriptSourceKey). A nil
// SlowScripts records nothing.
type SlowScripts struct {
	mu       sync.Mutex
	timeouts map[string]int
}

// slowScriptStrikes is how many timeouts set a script aside.
const slowScriptStrikes = 3

// NewSlowScripts returns an empty SlowScripts.
func NewSlowScripts() *SlowScripts {
	return &SlowScripts{timeouts: make(map[string]int)}
}

// Mark records one more timeout for url.
func (s *SlowScripts) Mark(url string) {
	if s == nil {
		return
	}
	key := scriptSourceKey(url)
	s.mu.Lock()
	s.timeouts[key]++
	s.mu.Unlock()
}

// Has reports whether url has timed out at least slowScriptStrikes times.
func (s *SlowScripts) Has(url string) bool {
	if s == nil {
		return false
	}
	key := scriptSourceKey(url)
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.timeouts[key] >= slowScriptStrikes
}
