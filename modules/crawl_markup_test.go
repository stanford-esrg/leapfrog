package modules

import (
	"context"
	"testing"

	"leapfrog/modules/jsengine"
)

// Markup a page's scripts write is routed like the page's own: resources at
// the page's depth, links at the next depth, and a <script src> only when
// document.write() wrote it.
func TestScriptWrittenMarkupIsRoutedLikeThePagesOwn(t *testing.T) {
	quietStdout(t)
	queue := NewCrawlQueue(context.Background(), 64)

	routeScriptMarkup("https://example.com/page", []jsengine.ScriptMarkup{
		{Kind: jsengine.MarkupHTML, API: "innerHTML", Text: `<img src="/card.jpg"><a href="/story">story</a><script src="/inert.js"></script>`},
		{Kind: jsengine.MarkupHTML, API: "document.write", Text: `<script src="/written.js"></script>`},
		{Kind: jsengine.MarkupCSS, API: "style", Text: `url("/hero.jpg")`},
		{Kind: jsengine.MarkupCSS, API: "insertRule", Text: `@font-face { src: url(/face.woff2) }`},
	}, 1, queue, testPolicy(), 0)

	tasks := drainTasks(t, queue)
	for url, kind := range map[string]CandidateKind{
		"https://example.com/card.jpg":   CandidateImage,
		"https://example.com/written.js": CandidateScript,
		"https://example.com/hero.jpg":   CandidateImage,
		"https://example.com/face.woff2": CandidateFont,
	} {
		task, ok := tasks[url]
		if !ok {
			t.Fatalf("%s was not queued; got %v", url, tasks)
		}
		if task.Kind != TaskResource || task.ResourceKind != kind || task.Depth != 1 || task.Priority {
			t.Errorf("%s: kind=%s resource=%s depth=%d priority=%v, want a %s resource at depth 1 outside the first lane",
				url, task.Kind, task.ResourceKind, task.Depth, task.Priority, kind)
		}
	}
	if source := tasks["https://example.com/card.jpg"].Source; source != "js:innerHTML:img[src]" {
		t.Errorf("source %q does not say where the script wrote it", source)
	}
	if task, ok := tasks["https://example.com/story"]; !ok || task.Kind != TaskPage || task.Depth != 2 {
		t.Errorf("the link was not queued as a page at the next depth: %+v (queued %v)", task, ok)
	}
	if _, ok := tasks["https://example.com/inert.js"]; ok {
		t.Errorf("a <script src> inserted with innerHTML was queued; a browser neither runs nor fetches it")
	}
}

// What a page's scripts discover gets first-lane slots of its own: the first
// ones in, media excepted, ahead of further pages.
func TestScriptDiscoveredResourcesGetFirstLaneSlots(t *testing.T) {
	quietStdout(t)
	queue := NewCrawlQueue(context.Background(), 64)
	policy := testPolicy()

	left := 2
	for _, u := range []string{"/clip.mp4", "/a.jpg", "/b.js", "/c.png"} {
		enqueueJSDiscoveredURL(jsengine.DiscoveredURL{URL: "https://example.com" + u, API: "fetch"},
			"https://example.com/page", 1, queue, policy, &left)
	}
	left = routeScriptMarkup("https://example.com/page", []jsengine.ScriptMarkup{
		{Kind: jsengine.MarkupHTML, API: "innerHTML", Text: `<img src="/d.jpg">`},
	}, 1, queue, policy, left)
	if left != 0 {
		t.Fatalf("%d slots left, want 0", left)
	}

	tasks := drainTasks(t, queue)
	for url, want := range map[string]bool{
		"https://example.com/clip.mp4": false, // media takes no slot
		"https://example.com/a.jpg":    true,
		"https://example.com/b.js":     true,
		"https://example.com/c.png":    false, // slots used up
		"https://example.com/d.jpg":    false,
	} {
		task, ok := tasks[url]
		if !ok {
			t.Fatalf("%s was not queued; got %v", url, tasks)
		}
		if task.Priority != want {
			t.Errorf("%s: priority %v, want %v", url, task.Priority, want)
		}
	}
}
