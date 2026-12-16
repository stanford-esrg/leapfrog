package modules

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"testing"
	"time"
)

// quietBreaker returns a breaker with its logging silenced, and the fake
// clock it reads, which the test advances by hand.
func quietBreaker(t *testing.T, threshold int, cooldown time.Duration) (*HostBreaker, *time.Time) {
	t.Helper()
	original := Stdout
	Stdout = io.Discard
	t.Cleanup(func() { Stdout = original })

	b := NewHostBreaker(threshold, cooldown)
	clock := time.Date(2026, 10, 22, 0, 0, 0, 0, time.UTC)
	b.now = func() time.Time { return clock }
	return b, &clock
}

var errDial = &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("i/o timeout")}

func TestHostBreakerSetsAsideAHostThatStopsAnswering(t *testing.T) {
	b, clock := quietBreaker(t, 3, time.Minute)
	const url = "https://img.example.com/a.jpg"

	b.Record(url, errDial)
	b.Record(url, errDial)
	if !b.Allow(url) {
		t.Fatalf("set aside before the threshold")
	}
	b.Record(url, errDial)
	if b.Allow(url) {
		t.Fatalf("not set aside after %d connection failures in a row", 3)
	}
	if !b.Allow("https://other.example.com/b.jpg") {
		t.Fatalf("another host was set aside too")
	}

	// After the cooldown one trial goes through; failing, it sets the host
	// aside again at once rather than after another full run of failures.
	*clock = clock.Add(61 * time.Second)
	if !b.Allow(url) {
		t.Fatalf("still set aside after the cooldown")
	}
	b.Record(url, errDial)
	if b.Allow(url) {
		t.Fatalf("a failed trial should set the host aside again at once")
	}

	// Answering at all brings it back.
	*clock = clock.Add(61 * time.Second)
	b.Record(url, nil)
	b.Record(url, errDial)
	b.Record(url, errDial)
	if !b.Allow(url) {
		t.Fatalf("a host that answered should need a full run of failures again")
	}
	if got := b.Summary(); got != "img.example.com trips=2 skipped=2" {
		t.Fatalf("summary %q", got)
	}
}

func TestHostBreakerCountsOnlyConnectionFailures(t *testing.T) {
	for _, c := range []struct {
		err  error
		want bool
	}{
		{errDial, true},
		{fmt.Errorf("fetch: %w", errDial), true},
		{&net.DNSError{Err: "no such host", Name: "gone.example.com"}, true},
		{errors.New(`fetch: Get "https://v.example.com/x": dial tcp4 212.77.99.26:443: i/o timeout`), true},
		{errors.New("fetch: net/http: TLS handshake timeout"), true},
		{fmt.Errorf("fetch: %w", context.Canceled), false},
		{errors.New("read body: unexpected EOF"), false},
		{nil, false},
	} {
		if got := isConnectionFailure(c.err); got != c.want {
			t.Errorf("%v: %v, want %v", c.err, got, c.want)
		}
	}
}

// Through the fetcher: once a host has refused enough connections, its
// fetches fail at once without dialling.
func TestFetcherSkipsAHostThatStoppedAnswering(t *testing.T) {
	b, _ := quietBreaker(t, 3, time.Minute)
	fetcher := &Fetcher{Client: &http.Client{Timeout: 2 * time.Second}, Breaker: b}

	// Nothing listens on port 1, so every dial is refused.
	const url = "http://127.0.0.1:1/x.jpg"
	for i := 0; i < 3; i++ {
		meta := fetcher.Fetch(url, CandidateImage, "")
		if meta.Error == nil || errors.Is(meta.Error, ErrHostBackedOff) {
			t.Fatalf("fetch %d: expected a connection failure, got %v", i, meta.Error)
		}
	}
	meta := fetcher.Fetch(url, CandidateImage, "")
	if !errors.Is(meta.Error, ErrHostBackedOff) {
		t.Fatalf("expected the host to be set aside, got %v", meta.Error)
	}
}
