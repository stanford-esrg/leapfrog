package jsengine

import (
	"strings"
	"testing"
	"time"
)

// runInlineScriptWith runs source as the only inline script of a page
// session with opts, and returns the session's result.
func runInlineScriptWith(t *testing.T, opts Options, source string) Result {
	t.Helper()
	session := NewPageJSSession("https://example.com/page", opts, nil)
	if err := session.ExecuteInline(Script{Source: source}, 0); err != nil {
		t.Fatalf("ExecuteInline: %v", err)
	}
	session.Seal()
	return session.Wait()
}

// Old inline scripts wrapped in HTML-like comments run as they do in a
// browser, instead of failing to parse.
func TestHTMLCommentWrappedScriptsRun(t *testing.T) {
	for name, source := range map[string]string{
		"plain": "\n<!--\nfetch('/plain');\n// -->\n",
		"cdata": "\n    <!--//--><![CDATA[//><!--\n    fetch('/cdata');\n    //--><!]]>\n",
		"close": "<!--\nfetch('/close');\n-->",
	} {
		result := runInlineScript(t, source)
		requireNoErrors(t, result)
		if !discovered(result, "https://example.com/"+name) {
			t.Errorf("%s: the wrapped script did not run (urls %v)", name, result.URLs)
		}
	}
}

// A script that parses is left exactly as it is: here a line starting with
// "<!--" is part of a template literal, not a comment.
func TestHTMLCommentRewriteLeavesScriptsThatParse(t *testing.T) {
	result := runInlineScript(t, "var t = `\n<!-- kept -->`;\n"+
		`if (t !== "\n<!-- kept -->") throw new Error("rewritten: " + t);`)
	requireNoErrors(t, result)
}

// Every place a script writes HTML or CSS keeps the text for the crawler, and
// only those: a <div>'s text and a <script>'s code are not markup.
func TestScriptWrittenMarkupIsKept(t *testing.T) {
	result := runInlineScriptWith(t, Options{MaxMarkupBytes: 1 << 20}, `
		var d = document.createElement("div");
		d.innerHTML = '<img src="/a.jpg">';
		d.insertAdjacentHTML("beforeend", '<img src="/b.jpg">');
		d.outerHTML = '<p><img src="/c.jpg"></p>';
		d.style.backgroundImage = "url(/bg.jpg)";
		d.style.setProperty("background-image", "url(/bg2.jpg)");
		d.setAttribute("style", "background:url(/bg3.jpg)");
		var s = document.createElement("style");
		s.textContent = "@import url(/x.css);";
		s.sheet.insertRule(".a{background:url(/rule.jpg)}", 0);
		new CSSStyleSheet().replaceSync(".b{background:url(/sheet.jpg)}");
		document.write('<img src="/w.jpg">');
		document.writeln('<img src="/wl.jpg">');

		d.innerHTML = '<img src="/a.jpg">'; // the same text again
		d.textContent = "<b>text, not markup</b>";
		d.style.color = "red";
		var sc = document.createElement("script");
		sc.textContent = "var x = '<img src=/code.jpg>'";
	`)
	requireNoErrors(t, result)

	want := []ScriptMarkup{
		{MarkupHTML, "innerHTML", `<img src="/a.jpg">`},
		{MarkupHTML, "insertAdjacentHTML", `<img src="/b.jpg">`},
		{MarkupHTML, "outerHTML", `<p><img src="/c.jpg"></p>`},
		{MarkupCSS, "style", "url(/bg.jpg)"},
		{MarkupCSS, "style", "url(/bg2.jpg)"},
		{MarkupCSS, "style", "background:url(/bg3.jpg)"},
		{MarkupCSS, "style.textContent", "@import url(/x.css);"},
		{MarkupCSS, "insertRule", ".a{background:url(/rule.jpg)}"},
		{MarkupCSS, "replaceSync", ".b{background:url(/sheet.jpg)}"},
		{MarkupHTML, "document.write", `<img src="/w.jpg">`},
		{MarkupHTML, "document.write", `<img src="/wl.jpg">`},
	}
	kept := map[ScriptMarkup]bool{}
	for _, m := range result.Markup {
		kept[m] = true
	}
	for _, m := range want {
		if !kept[m] {
			t.Errorf("not kept: %+v", m)
		}
	}
	if len(result.Markup) != len(want) {
		t.Errorf("kept %d texts, want %d: %+v", len(result.Markup), len(want), result.Markup)
	}
}

func TestScriptMarkupIsNotKeptByDefault(t *testing.T) {
	result := runInlineScript(t, `document.createElement("div").innerHTML = '<img src="/a.jpg">';`)
	requireNoErrors(t, result)
	if len(result.Markup) != 0 {
		t.Fatalf("Options without MaxMarkupBytes kept %+v", result.Markup)
	}
}

func TestScriptMarkupStopsAtItsBound(t *testing.T) {
	one := `<img src="/1.jpg">`
	result := runInlineScriptWith(t, Options{MaxMarkupBytes: 2 * len(one)}, `
		var d = document.createElement("div");
		d.innerHTML = '<img src="/1.jpg">';
		d.innerHTML = '<img src="/2.jpg">';
		d.innerHTML = '<img src="/3.jpg">';
	`)
	requireNoErrors(t, result)
	if len(result.Markup) != 2 || result.MarkupDropped != 1 {
		t.Fatalf("kept %d and dropped %d, want 2 and 1", len(result.Markup), result.MarkupDropped)
	}
	if !strings.Contains(result.Markup[1].Text, "/2.jpg") {
		t.Fatalf("the first writes should be the ones kept: %+v", result.Markup)
	}
}

// A var redeclaring a catch parameter compiles and runs as in a browser
// (goja fork, third_party/goja/README-LEAPFROG.md); EJS templates do this.
func TestVarRedeclaringACatchParameterRuns(t *testing.T) {
	result := runInlineScript(t, `
		try { throw new Error("x") } catch (e) { var e = new Error("y"); fetch("/caught-" + e.message) }
	`)
	requireNoErrors(t, result)
	if !discovered(result, "https://example.com/caught-y") {
		t.Fatalf("the catch block did not run as a browser runs it (urls %v)", result.URLs)
	}
}

// A script's budget is wall-clock time from when it starts running: a busy
// script and one blocked past its budget are both stopped.
func TestScriptBudgetStopsAScriptThatRunsOver(t *testing.T) {
	start := time.Now()
	result := runInlineScriptWith(t, Options{TimeoutMs: 100}, `for (;;) {}`)
	if len(result.Errors) == 0 || !strings.Contains(result.Errors[0].Error(), "timeout") {
		t.Fatalf("a busy script should time out, got %v", result.Errors)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("a busy script took %v to stop under a 100 ms budget", elapsed)
	}

	slowFetch := func(url string, _ map[string]string) (RealFetchResult, bool) {
		if strings.HasSuffix(url, "/slow") {
			time.Sleep(300 * time.Millisecond)
		}
		return RealFetchResult{StatusCode: 200, ContentType: "application/json", Body: []byte("{}")}, true
	}
	result = runInlineScriptWith(t, Options{TimeoutMs: 100, FetchResource: slowFetch},
		`fetch("/slow"); fetch("/after");`)
	if discovered(result, "https://example.com/after") || len(result.Errors) == 0 {
		t.Fatalf("a script blocked past its budget should be stopped (urls %v, errors %v)", result.URLs, result.Errors)
	}
}

// TimeoutFor gives the scripts it names a budget of their own.
func TestTimeoutForGivesAScriptItsOwnBudget(t *testing.T) {
	var timedOut []string
	session := NewPageJSSession("https://example.com/page", Options{
		TimeoutMs: 100,
		TimeoutFor: func(u string) int {
			if strings.HasSuffix(u, "/long.js") {
				return 2000
			}
			return 0
		},
		OnScriptTimeout: func(u string) { timedOut = append(timedOut, u) },
	}, nil)
	const busy = `var t = Date.now(); while (Date.now() - t < 300) {}`
	for i, u := range []string{"https://example.com/long.js", "https://example.com/short.js"} {
		ticket, err := session.ExpectExternalScript(u, i)
		if err != nil {
			t.Fatalf("ExpectExternalScript: %v", err)
		}
		if err := ticket.Complete(Script{Source: busy}, true, nil); err != nil {
			t.Fatalf("Complete: %v", err)
		}
	}
	session.Seal()
	session.Wait()
	if strings.Join(timedOut, " ") != "https://example.com/short.js" {
		t.Errorf("timed out: %v, want only short.js", timedOut)
	}
}

// OnScriptTimeout hears of an external script that ran out its budget, and
// not of one that finished, threw or failed to compile.
func TestScriptTimeoutHook(t *testing.T) {
	var timedOut []string
	session := NewPageJSSession("https://example.com/page", Options{
		TimeoutMs:       100,
		OnScriptTimeout: func(u string) { timedOut = append(timedOut, u) },
	}, nil)
	for i, src := range map[string]string{
		"https://example.com/ok.js":     `var ok = 1;`,
		"https://example.com/throws.js": `throw new Error("x");`,
		"https://example.com/busy.js":   `for (;;) {}`,
		"https://example.com/broken.js": `var = ;`,
	} {
		ticket, err := session.ExpectExternalScript(i, 0)
		if err != nil {
			t.Fatalf("ExpectExternalScript: %v", err)
		}
		if err := ticket.Complete(Script{Source: src}, true, nil); err != nil {
			t.Fatalf("Complete: %v", err)
		}
	}
	session.Seal()
	session.Wait()
	if strings.Join(timedOut, " ") != "https://example.com/busy.js" {
		t.Errorf("timed out: %v", timedOut)
	}
}
