package modules

import (
	"context"
	"io"
	"testing"
	"time"

	"leapfrog/modules/jsengine"
)

// quietStdout silences the package logger for tests that log from several
// goroutines, which captureStdout's bytes.Buffer is not safe for.
func quietStdout(t *testing.T) {
	t.Helper()
	original := Stdout
	Stdout = io.Discard
	t.Cleanup(func() { Stdout = original })
}

// drainQueue acts as the crawl workers: it takes tasks until the queue
// closes, and returns their URLs.
func drainQueue(t *testing.T, queue *CrawlQueue) []string {
	t.Helper()
	go queue.WaitAndClose()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var urls []string
	for {
		task, ok := queue.Next(ctx)
		if !ok {
			if ctx.Err() != nil {
				t.Fatalf("the queue never closed; got %v", urls)
			}
			return urls
		}
		urls = append(urls, task.URL)
		queue.Done()
	}
}

func contains(urls []string, want string) bool {
	for _, u := range urls {
		if u == want {
			return true
		}
	}
	return false
}

// Page JS runs off the crawl workers: CrawlSeed hands the page's scripts to
// its session and returns, rather than waiting for them to run -- and the
// session keeps the queue open until what they find has been queued.
func TestCrawlSeedDoesNotWaitForThePagesJS(t *testing.T) {
	quietStdout(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	queue := NewCrawlQueue(ctx, 64)

	html := `<html><head></head><body><script>
		var t = Date.now(); while (Date.now() - t < 400) {}
		fetch("/found-by-js");
	</script></body></html>`

	start := time.Now()
	if err := CrawlSeed("https://example.com/", html, nil, 0, queue, testPolicy(), nil, nil); err != nil {
		t.Fatalf("CrawlSeed: %v", err)
	}
	if took := time.Since(start); took > 200*time.Millisecond {
		t.Fatalf("CrawlSeed waited %v for the page's JS", took)
	}

	if urls := drainQueue(t, queue); !contains(urls, "https://example.com/found-by-js") {
		t.Fatalf("the queue closed before the page's JS discoveries were queued: %v", urls)
	}
}

// The worker that fetches a page's last script hands it over and moves on,
// though settling that ticket runs the page's whole session.
func TestCompletingAPagesLastScriptDoesNotWaitForTheSession(t *testing.T) {
	quietStdout(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	queue := NewCrawlQueue(ctx, 64)

	html := `<html><head><script src="/app.js"></script></head><body></body></html>`
	if err := CrawlSeed("https://example.com/", html, nil, 0, queue, testPolicy(), nil, nil); err != nil {
		t.Fatalf("CrawlSeed: %v", err)
	}

	next, cancelNext := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelNext()
	script, ok := queue.Next(next)
	if !ok {
		t.Fatalf("the page's script was never queued")
	}
	if script.JSTicket == nil {
		t.Fatalf("expected the queued script to carry its page's ticket: %+v", script)
	}

	start := time.Now()
	completeTicket(script.JSTicket, jsengine.Script{
		PageURL:   script.ParentURL,
		ScriptURL: script.URL,
		Source:    `var t = Date.now(); while (Date.now() - t < 400) {} fetch("/from-app-js");`,
	}, true, nil, nil)
	if took := time.Since(start); took > 100*time.Millisecond {
		t.Fatalf("completing the last ticket waited %v", took)
	}
	queue.Done() // the script task itself, as its worker would

	if urls := drainQueue(t, queue); !contains(urls, "https://example.com/from-app-js") {
		t.Fatalf("the queue closed before the script's discoveries were queued: %v", urls)
	}
}
