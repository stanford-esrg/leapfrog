package modules

import (
	"context"
	"testing"
	"time"
)

// drainTasks is drainQueue for a test that needs the tasks themselves.
func drainTasks(t *testing.T, queue *CrawlQueue) map[string]CrawlTask {
	t.Helper()
	go queue.WaitAndClose()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	tasks := map[string]CrawlTask{}
	for {
		task, ok := queue.Next(ctx)
		if !ok {
			if ctx.Err() != nil {
				t.Fatalf("the queue never closed; got %v", tasks)
			}
			return tasks
		}
		tasks[task.URL] = task
		queue.Done()
	}
}

// A page's frames are fetched with it, wherever they are hosted: at the
// page's own depth, so even a last-hop page gets its frames, and in the
// first lane.
func TestFramesAreFetchedAsPartOfTheirPage(t *testing.T) {
	quietStdout(t)
	queue := NewCrawlQueue(context.Background(), 64)

	html := `<html><body>
		<iframe src="https://ads.example.net/frame.html"></iframe>
		<iframe src="/local-frame.html"></iframe>
		<a href="/next">next</a>
	</body></html>`
	// testPolicy allows 2 hops, so this page's links are out of reach.
	if err := CrawlSeed("https://example.com/page", html, nil, 2, queue, testPolicy(), nil, nil); err != nil {
		t.Fatalf("CrawlSeed: %v", err)
	}

	tasks := drainTasks(t, queue)
	for _, url := range []string{"https://ads.example.net/frame.html", "https://example.com/local-frame.html"} {
		task, ok := tasks[url]
		if !ok {
			t.Fatalf("frame %s was not queued; got %v", url, tasks)
		}
		if task.Kind != TaskPage || task.Depth != 2 || !task.Priority {
			t.Errorf("frame %s: kind=%s depth=%d priority=%v, want a page task at depth 2 with priority",
				url, task.Kind, task.Depth, task.Priority)
		}
	}
	if _, ok := tasks["https://example.com/next"]; ok {
		t.Errorf("a link past the hop limit was queued")
	}
}

// An off-site frame's document is crawled like any page, but what it frames
// or links to off the seed's site is not: no ads inside ads.
func TestAnOffSiteFramesOwnFramesAndLinksAreNotFollowed(t *testing.T) {
	quietStdout(t)
	queue := NewCrawlQueue(context.Background(), 64)

	html := `<html><body>
		<img src="https://ads.example.net/creative.png">
		<iframe src="https://ads2.example.org/inner.html"></iframe>
		<a href="https://ads.example.net/more">more</a>
	</body></html>`
	if err := CrawlSeed("https://ads.example.net/frame.html", html, nil, 1, queue, testPolicy(), nil, nil); err != nil {
		t.Fatalf("CrawlSeed: %v", err)
	}

	tasks := drainTasks(t, queue)
	if _, ok := tasks["https://ads.example.net/creative.png"]; !ok {
		t.Errorf("the frame's own image was not queued, so the frame would replay without it")
	}
	for _, url := range []string{"https://ads2.example.org/inner.html", "https://ads.example.net/more"} {
		if _, ok := tasks[url]; ok {
			t.Errorf("%s was queued from an off-site frame", url)
		}
	}
}
