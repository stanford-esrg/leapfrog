package modules

import (
	"context"
	"errors"
	"fmt"
	"net"
	"sort"
	"strings"
	"sync"
	"time"
)

// ErrHostBackedOff is returned for a fetch skipped because its host has
// stopped answering (see HostBreaker).
var ErrHostBackedOff = errors.New("host not answering; fetch skipped")

// HostBreaker is a per-host circuit breaker: it skips fetches for a host that
// has stopped accepting connections, so its queued tasks do not each hold a
// worker for the full dial timeout.
//
// After threshold consecutive connection failures (dial and TLS timeouts,
// refusals, DNS), the host's fetches are skipped for cooldown. The next fetch
// is a trial: a failure sets the host aside again at once, any response
// restores it. An error status counts as answering. A nil *HostBreaker never
// skips anything.
type HostBreaker struct {
	threshold int
	cooldown  time.Duration
	now       func() time.Time

	mu    sync.Mutex
	hosts map[string]*hostState
}

type hostState struct {
	failures  int       // consecutive connection failures
	openUntil time.Time // fetches skipped until then
	tripped   bool      // set aside at least once and not answered since
	trips     int       // times set aside, for Summary
	skipped   int       // fetches turned away, for Summary
}

// NewHostBreaker returns a breaker that sets a host aside for cooldown after
// threshold consecutive connection failures, or nil (never skip) if
// threshold <= 0.
func NewHostBreaker(threshold int, cooldown time.Duration) *HostBreaker {
	if threshold <= 0 {
		return nil
	}
	return &HostBreaker{
		threshold: threshold,
		cooldown:  cooldown,
		now:       time.Now,
		hosts:     make(map[string]*hostState),
	}
}

// Allow reports whether a fetch of rawURL should go ahead, counting the ones
// it turns away.
func (b *HostBreaker) Allow(rawURL string) bool {
	if b == nil {
		return true
	}
	host := hostOnly(rawURL)
	b.mu.Lock()
	defer b.mu.Unlock()
	state := b.hosts[host]
	if state == nil || !b.now().Before(state.openUntil) {
		return true
	}
	state.skipped++
	return false
}

// Record notes how a fetch of rawURL went: err is the fetch's error, nil when
// the host answered at all.
func (b *HostBreaker) Record(rawURL string, err error) {
	if b == nil {
		return
	}
	host := hostOnly(rawURL)
	failed := isConnectionFailure(err)

	b.mu.Lock()
	defer b.mu.Unlock()
	state := b.hosts[host]
	if state == nil {
		if !failed {
			return
		}
		state = &hostState{}
		b.hosts[host] = state
	}
	if !failed {
		state.failures = 0
		state.tripped = false
		return
	}
	state.failures++
	// A failed trial after a cooldown sets the host aside again at once.
	if state.failures >= b.threshold || state.tripped {
		state.tripped = true
		state.failures = 0
		state.trips++
		state.openUntil = b.now().Add(b.cooldown)
		fmt.Fprintf(Stdout, "host-backoff host=%s trips=%d cooldown=%s\n", host, state.trips, b.cooldown)
	}
}

// Summary lists the hosts that were set aside, for the run's summary.
func (b *HostBreaker) Summary() string {
	if b == nil {
		return "off"
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	var lines []string
	for host, state := range b.hosts {
		if state.trips > 0 {
			lines = append(lines, fmt.Sprintf("%s trips=%d skipped=%d", host, state.trips, state.skipped))
		}
	}
	if len(lines) == 0 {
		return "no host set aside"
	}
	sort.Strings(lines)
	return strings.Join(lines, "; ")
}

// isConnectionFailure reports whether err means the host could not be reached
// at all, as opposed to answering badly or the crawl ending.
func isConnectionFailure(err error) bool {
	// The crawl ending cancels fetches in flight; that says nothing about the
	// host. A dial that timed out does, even when it surfaces as a deadline.
	if err == nil || errors.Is(err, context.Canceled) {
		return false
	}
	var opErr *net.OpError
	if errors.As(err, &opErr) && opErr.Op == "dial" {
		return true
	}
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		return true
	}
	// gowarc's dialer does not always keep the chain: fall back to its text.
	msg := err.Error()
	for _, sign := range []string{"dial tcp", "TLS handshake timeout", "connection refused", "no such host"} {
		if strings.Contains(msg, sign) {
			return true
		}
	}
	return false
}
