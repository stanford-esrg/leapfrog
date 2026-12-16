package modules

import (
	"leapfrog/modules/jsengine"
	"strings"
	"testing"
)

func TestOrderScriptsForExecutionDefersExternalScriptsToEnd(t *testing.T) {
	// Document order: sync inline, deferred external, sync external, sync
	// inline, deferred external. A browser runs the deferred scripts after
	// every synchronous one, in their own order.
	scripts := []jsengine.Script{
		{Kind: jsengine.InlineScript, Source: "sync-inline-1"},
		{Kind: jsengine.ExternalScript, ScriptURL: "deferred-1", Defer: true},
		{Kind: jsengine.ExternalScript, ScriptURL: "sync-external-1"},
		{Kind: jsengine.InlineScript, Source: "sync-inline-2"},
		{Kind: jsengine.ExternalScript, ScriptURL: "deferred-2", Defer: true},
	}

	ordered := orderScriptsForExecution(scripts)

	got := make([]string, len(ordered))
	for i, s := range ordered {
		if s.ScriptURL != "" {
			got[i] = s.ScriptURL
		} else {
			got[i] = s.Source
		}
	}

	want := []string{"sync-inline-1", "sync-external-1", "sync-inline-2", "deferred-1", "deferred-2"}
	if len(got) != len(want) {
		t.Fatalf("expected %d scripts, got %d: %v", len(want), len(got), got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("expected order %v, got %v", want, got)
		}
	}
}

func TestOrderScriptsForExecutionRunsAsyncScriptsAfterInlineOnes(t *testing.T) {
	// An async library calls a function that a later inline script defines.
	// In a browser the inline script has run by the time the library arrives.
	scripts := []jsengine.Script{
		{Kind: jsengine.ExternalScript, ScriptURL: "async-library", Attrs: map[string]string{"async": ""}},
		{Kind: jsengine.InlineScript, Source: "defines-window.eb"},
		{Kind: jsengine.ExternalScript, ScriptURL: "deferred", Defer: true},
		{Kind: jsengine.ExternalScript, ScriptURL: "sync-external"},
		{Kind: jsengine.InlineScript, Source: "async-on-inline-is-ignored", Attrs: map[string]string{"async": ""}},
	}

	ordered := orderScriptsForExecution(scripts)

	var got []string
	for _, s := range ordered {
		if s.ScriptURL != "" {
			got = append(got, s.ScriptURL)
		} else {
			got = append(got, s.Source)
		}
	}
	want := []string{"defines-window.eb", "sync-external", "async-on-inline-is-ignored", "async-library", "deferred"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("expected order %v, got %v", want, got)
	}
}

func TestOrderScriptsForExecutionIgnoresDeferOnInlineScripts(t *testing.T) {
	// defer has no effect on an inline script, even with the attribute present
	// (see TestExtractScriptsFromHTMLCapturesDeferAttribute).
	scripts := []jsengine.Script{
		{Kind: jsengine.InlineScript, Source: "inline-with-defer-attribute", Defer: true},
		{Kind: jsengine.ExternalScript, ScriptURL: "sync-external", Defer: false},
	}

	ordered := orderScriptsForExecution(scripts)

	if ordered[0].Source != "inline-with-defer-attribute" {
		t.Fatalf(
			"expected the inline script (defer has no effect on it) to stay first, got order: %+v",
			ordered,
		)
	}
}

func TestOrderScriptsForExecutionPreservesOrderWhenNothingIsDeferred(t *testing.T) {
	scripts := []jsengine.Script{
		{Kind: jsengine.ExternalScript, ScriptURL: "a"},
		{Kind: jsengine.InlineScript, Source: "b"},
		{Kind: jsengine.ExternalScript, ScriptURL: "c"},
	}

	ordered := orderScriptsForExecution(scripts)

	want := []string{"a", "b", "c"}
	for i, w := range want {
		got := ordered[i].ScriptURL
		if got == "" {
			got = ordered[i].Source
		}
		if got != w {
			t.Fatalf("expected unchanged order %v, got a mismatch at index %d: %q", want, i, got)
		}
	}
}
