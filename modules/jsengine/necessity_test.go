package jsengine

import "testing"

// necessityFor returns the entry for scriptURL ("" for inline script).
func necessityFor(t *testing.T, result Result, scriptURL string) ScriptNecessity {
	t.Helper()
	for _, entry := range result.Necessity {
		if entry.ScriptURL == scriptURL {
			return entry
		}
	}
	t.Fatalf("no necessity entry for %q (have %v)", scriptURL, result.Necessity)
	return ScriptNecessity{}
}

func TestNecessitySignalsFromInlineScript(t *testing.T) {
	result := runInlineScript(t, `
		document.addEventListener("click", function () {});
		var img = document.createElement("img");
		img.src = "/hero.png";
		fetch("/api/items");
	`)
	requireNoErrors(t, result)

	entry := necessityFor(t, result, "")
	if !entry.Executed || entry.Failed {
		t.Fatalf("expected a clean execution, got executed=%v failed=%v", entry.Executed, entry.Failed)
	}
	for _, signal := range []Signal{SignalListener, SignalMediaSrc, SignalNetwork} {
		if entry.Signals[signal] == 0 {
			t.Errorf("expected signal %q, got %v", signal, entry.Signals)
		}
	}
}

// A script that only computes must come back executed, unfailed and with no
// signals -- the one state that lets a consumer call it unnecessary.
func TestNecessityNoSignalsFromInertScript(t *testing.T) {
	result := runInlineScript(t, `var total = 0; for (var i = 0; i < 10; i++) total += i;`)
	requireNoErrors(t, result)

	entry := necessityFor(t, result, "")
	if !entry.Executed || entry.Failed {
		t.Fatalf("expected a clean execution, got executed=%v failed=%v", entry.Executed, entry.Failed)
	}
	if len(entry.Signals) != 0 {
		t.Errorf("expected no signals, got %v", entry.Signals)
	}
}

// A script that throws is marked Failed, so an empty signal set is not read
// as "does nothing".
func TestNecessityFailedScriptIsMarked(t *testing.T) {
	result := runInlineScript(t, `throw new Error("boom");`)
	if len(result.Errors) == 0 {
		t.Fatal("expected the thrown error to surface")
	}

	entry := necessityFor(t, result, "")
	if !entry.Executed || !entry.Failed {
		t.Fatalf("expected executed and failed, got executed=%v failed=%v", entry.Executed, entry.Failed)
	}
}

// Signals raised inside a setTimeout callback belong to the script that
// queued it, even though the callback runs during the post-script drain.
func TestNecessityAttributesDrainedTimerToQueueingScript(t *testing.T) {
	result := runInlineScript(t, `
		setTimeout(function () { fetch("/deferred"); }, 0);
	`)
	requireNoErrors(t, result)

	entry := necessityFor(t, result, "")
	if entry.Signals[SignalNetwork] == 0 {
		t.Errorf("expected the deferred fetch attributed to the queueing script, got %v", entry.Signals)
	}
}

// Signals raised inside a DOMContentLoaded listener belong to the script
// that registered it, not to whatever the drain is doing at dispatch time.
func TestNecessityAttributesLifecycleListenerToRegisteringScript(t *testing.T) {
	result := runInlineScript(t, `
		document.addEventListener("DOMContentLoaded", function () {
			var s = document.createElement("script");
			s.src = "/late.js";
		});
	`)
	requireNoErrors(t, result)

	entry := necessityFor(t, result, "")
	if entry.Signals[SignalScriptInject] == 0 {
		t.Errorf("expected the listener's script injection attributed to the registering script, got %v", entry.Signals)
	}
}

// Scanned URLs come from a script's text, not what the script does, so they
// carry no signal.
func TestNecessityScannedURLsCarryNoSignal(t *testing.T) {
	for _, api := range []string{"static-scan", "webpack-chunk"} {
		if signal, ok := signalForAPI[api]; ok {
			t.Errorf("%s should carry no signal, got %q", api, signal)
		}
	}
}

// Every call counts as a signal, even past the MaxURLs cap that drops the
// URLs themselves.
func TestNecessitySignalsRecordedOncePastURLCap(t *testing.T) {
	session := NewPageJSSession("https://example.com/page", Options{MaxURLs: 1}, nil)
	if err := session.ExecuteInline(Script{Source: `
		fetch("/one");
		fetch("/two");
		fetch("/three");
	`}, 0); err != nil {
		t.Fatalf("ExecuteInline: %v", err)
	}
	session.Seal()
	result := session.Wait()
	requireNoErrors(t, result)

	if len(result.URLs) != 1 {
		t.Fatalf("expected MaxURLs to cap recorded URLs at 1, got %d", len(result.URLs))
	}
	entry := necessityFor(t, result, "")
	if entry.Signals[SignalNetwork] != 3 {
		t.Errorf("expected all 3 fetches counted past the URL cap, got %v", entry.Signals)
	}
}

// signalsFor runs one inline script and returns the signals attributed to it.
func signalsFor(t *testing.T, source string) map[Signal]int {
	t.Helper()

	session := NewPageJSSession(
		"https://example.com/",
		Options{TimeoutMs: 1000, DrainTimeoutMs: 1000, MaxURLs: 100},
		nil,
	)

	if err := session.ExecuteInline(Script{Source: source}, 0); err != nil {
		t.Fatalf("inline script: %v", err)
	}
	session.Seal()

	result := session.Wait()

	for _, entry := range result.Necessity {
		if entry.ScriptURL == "" {
			return entry.Signals
		}
	}

	return nil
}

func TestNecessityDOMSignals(t *testing.T) {
	cases := []struct {
		name   string
		source string
		want   Signal
	}{
		{
			name:   "appendChild builds structure",
			source: `document.body.appendChild(document.createElement("div"));`,
			want:   SignalDOMInsert,
		},
		{
			name:   "insertBefore builds structure",
			source: `document.body.insertBefore(document.createElement("div"), null);`,
			want:   SignalDOMInsert,
		},
		{
			name:   "removeChild changes structure",
			source: `document.body.removeChild(document.createElement("div"));`,
			want:   SignalDOMRemove,
		},
		{
			name:   "textContent writes text",
			source: `document.body.textContent = "hello";`,
			want:   SignalDOMText,
		},
		{
			name:   "innerHTML writes content",
			source: `document.body.innerHTML = "<p>hi</p>";`,
			want:   SignalDOMText,
		},
		{
			name:   "classList restyles",
			source: `document.body.classList.add("dark");`,
			want:   SignalDOMStyle,
		},
		{
			name:   "style.setProperty restyles",
			source: `document.body.style.setProperty("color", "red");`,
			want:   SignalDOMStyle,
		},
		{
			name:   "setAttribute of class restyles",
			source: `document.body.setAttribute("class", "dark");`,
			want:   SignalDOMStyle,
		},
		{
			name:   "setAttribute of anything else is an attribute write",
			source: `document.body.setAttribute("data-x", "1");`,
			want:   SignalDOMAttr,
		},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			signals := signalsFor(t, testCase.source)
			if signals[testCase.want] == 0 {
				t.Fatalf("expected %s, got %v", testCase.want, signals)
			}
		})
	}
}

func TestNecessityInnerHTMLCountsAsBothTextAndStructure(t *testing.T) {
	// Assigning markup writes content and builds structure in one act.
	signals := signalsFor(t, `document.body.innerHTML = "<p>hi</p>";`)

	if signals[SignalDOMText] == 0 || signals[SignalDOMInsert] == 0 {
		t.Fatalf("expected both dom-text and dom-insert, got %v", signals)
	}
}

func TestNecessityDetachedNodesAreNotEvidence(t *testing.T) {
	// Creating a node changes nothing; only inserting it is evidence.
	signals := signalsFor(t, `
		var d = document.createElement("div");
		var t = document.createTextNode("hi");
	`)

	for _, signal := range []Signal{SignalDOMInsert, SignalDOMText, SignalDOMStyle, SignalDOMAttr} {
		if signals[signal] != 0 {
			t.Errorf("%s should not fire for a detached node: %v", signal, signals)
		}
	}
}

func TestNecessitySrcWriteIsNotCountedTwice(t *testing.T) {
	// A src write is a URL-discovery signal, not also an attribute write.
	signals := signalsFor(t, `
		var i = document.createElement("img");
		i.src = "/hero.png";
	`)

	if signals[SignalMediaSrc] == 0 {
		t.Fatalf("expected media-src, got %v", signals)
	}
	if signals[SignalDOMAttr] != 0 {
		t.Errorf("src write should not also be dom-attr: %v", signals)
	}
}

func TestNecessityScriptInjectionCountedOncePerScript(t *testing.T) {
	// Setting a script's src and attaching it are one injection.
	for name, source := range map[string]string{
		"src then append": `
			var s = document.createElement("script");
			s.src = "/chunk.js";
			document.body.appendChild(s);
		`,
		"setAttribute then append": `
			var s = document.createElement("script");
			s.setAttribute("src", "/chunk.js");
			document.body.appendChild(s);
		`,
		"src alone": `
			var s = document.createElement("script");
			s.src = "/chunk.js";
		`,
	} {
		t.Run(name, func(t *testing.T) {
			signals := signalsFor(t, source)
			if got := signals[SignalScriptInject]; got != 1 {
				t.Errorf("expected exactly one script-inject, got %d: %v", got, signals)
			}
		})
	}
}

func TestNecessityStyleWritesAreObserved(t *testing.T) {
	// `el.style.color = ...` is an ordinary property write, observed by a trap
	// because CSS property names are open-ended.
	for name, source := range map[string]string{
		"style property": `
			var d = document.createElement("div");
			d.style.color = "red";
		`,
		"cssText wholesale": `
			var d = document.createElement("div");
			d.style.cssText = "color:red;display:none";
		`,
		"className": `
			var d = document.createElement("div");
			d.className = "hero";
		`,
	} {
		t.Run(name, func(t *testing.T) {
			signals := signalsFor(t, source)
			if signals[SignalDOMStyle] == 0 {
				t.Errorf("expected dom-style, got %v", signals)
			}
		})
	}
}

func TestNecessityRestyleCountedOncePerAct(t *testing.T) {
	// These note dom-style in their own stubs; the style trap and className
	// accessor must not count them again.
	for name, source := range map[string]string{
		"setProperty": `
			var d = document.createElement("div");
			d.style.setProperty("color", "red");
		`,
		"classList.add": `
			var d = document.createElement("div");
			d.classList.add("hero");
		`,
		"setAttribute class": `
			var d = document.createElement("div");
			d.setAttribute("class", "hero");
		`,
	} {
		t.Run(name, func(t *testing.T) {
			signals := signalsFor(t, source)
			if got := signals[SignalDOMStyle]; got != 1 {
				t.Errorf("expected exactly one dom-style, got %d: %v", got, signals)
			}
		})
	}
}

func TestNecessityStyleReadsAreNotEvidence(t *testing.T) {
	// Reading a style, including via getComputedStyle, is not a restyle.
	for name, source := range map[string]string{
		"read style property": `
			var d = document.createElement("div");
			var c = d.style.color;
		`,
		"read className": `
			var d = document.createElement("div");
			var c = d.className;
		`,
		"getComputedStyle": `
			var d = document.createElement("div");
			var s = getComputedStyle(d);
			var v = s.display;
		`,
	} {
		t.Run(name, func(t *testing.T) {
			signals := signalsFor(t, source)
			if signals[SignalDOMStyle] != 0 {
				t.Errorf("expected no dom-style, got %v", signals)
			}
		})
	}
}

func TestNecessityStyleAndClassWritesRoundTrip(t *testing.T) {
	// The observing wrappers forward every write, and className stays in step
	// with classList. The script throws on any mismatch.
	session := NewPageJSSession(
		"https://example.com/",
		Options{TimeoutMs: 1000, DrainTimeoutMs: 1000, MaxURLs: 100},
		nil,
	)
	if err := session.ExecuteInline(Script{Source: `
		var d = document.createElement("div");
		d.style.color = "red";
		if (d.style.color !== "red") { throw new Error("style write lost"); }
		d.style.setProperty("width", "1px");
		if (d.style.getPropertyValue("width") !== "1px") { throw new Error("setProperty lost"); }
		d.className = "a b";
		if (d.className !== "a b") { throw new Error("className lost"); }
		if (!d.classList.contains("a")) { throw new Error("classList did not follow className"); }
		d.classList.add("c");
		if (d.className !== "a b c") { throw new Error("className did not follow classList"); }
		d.setAttribute("class", "z");
		if (d.className !== "z") { throw new Error("setAttribute did not update className"); }
	`}, 0); err != nil {
		t.Fatalf("inline script: %v", err)
	}
	session.Seal()

	if errs := session.Wait().Errors; len(errs) != 0 {
		t.Fatalf("style/class writes did not round-trip: %v", errs)
	}
}

func TestNecessityHandlerAssignmentIsObserved(t *testing.T) {
	// `el.onclick = fn` is a plain property write, seen only through the set
	// trap in newPermissiveFallback.
	for name, source := range map[string]string{
		"element onclick": `
			var d = document.createElement("div");
			d.onclick = function () {};
		`,
		"element onmouseover": `
			var d = document.createElement("div");
			d.onmouseover = function () {};
		`,
		"document handler": `document.onreadystatechange = function () {};`,
	} {
		t.Run(name, func(t *testing.T) {
			signals := signalsFor(t, source)
			if signals[SignalListener] == 0 {
				t.Errorf("expected listener, got %v", signals)
			}
		})
	}
}

func TestNecessityNonHandlerWritesAreNotListeners(t *testing.T) {
	// The trap keys off "looks like a handler AND is callable", so neither
	// half alone counts. Reading a handler is not evidence either.
	for name, source := range map[string]string{
		"handler name, string value": `
			var d = document.createElement("div");
			d.onclick = "alert(1)";
		`,
		"callable, ordinary name": `
			var d = document.createElement("div");
			d.myCallback = function () {};
		`,
		"reading a handler": `
			var d = document.createElement("div");
			var read = d.onclick;
		`,
	} {
		t.Run(name, func(t *testing.T) {
			signals := signalsFor(t, source)
			if signals[SignalListener] != 0 {
				t.Errorf("expected no listener, got %v", signals)
			}
		})
	}
}

func TestNecessityHandlerTrapPreservesWrites(t *testing.T) {
	// The set trap forwards every write, so accessors still round-trip
	// through the proxy. The script throws if a value is lost.
	session := NewPageJSSession(
		"https://example.com/",
		Options{TimeoutMs: 1000, DrainTimeoutMs: 1000, MaxURLs: 100},
		nil,
	)
	if err := session.ExecuteInline(Script{Source: `
		var d = document.createElement("div");
		d.textContent = "hello";
		if (d.textContent !== "hello") { throw new Error("textContent lost"); }
		d.className = "hero";
		if (d.className !== "hero") { throw new Error("className lost"); }
		var s = document.createElement("script");
		s.src = "/a.js";
		if (s.src !== "/a.js") { throw new Error("src lost"); }
	`}, 0); err != nil {
		t.Fatalf("inline script: %v", err)
	}
	session.Seal()

	if errs := session.Wait().Errors; len(errs) != 0 {
		t.Fatalf("writes did not round-trip through the proxy: %v", errs)
	}
}

func TestNecessityScriptInjectionDedupeIsPerURL(t *testing.T) {
	// Injection dedupe is per script URL, not per page.
	signals := signalsFor(t, `
		var a = document.createElement("script");
		a.src = "/one.js";
		document.body.appendChild(a);
		var b = document.createElement("script");
		b.src = "/two.js";
		document.body.appendChild(b);
	`)

	if got := signals[SignalScriptInject]; got != 2 {
		t.Errorf("expected one script-inject per injected script (2), got %d: %v", got, signals)
	}
}

func TestNecessityTextContentRoundTrips(t *testing.T) {
	// The accessor has to behave like the data property it replaced.
	signals := signalsFor(t, `
		document.body.textContent = "hello";
		if (document.body.textContent !== "hello") { throw new Error("readback failed"); }
		document.body.innerHTML = "<p>x</p>";
		if (document.body.innerHTML !== "<p>x</p>") { throw new Error("innerHTML readback failed"); }
	`)

	if signals[SignalDOMText] < 2 {
		t.Fatalf("expected two text writes, got %v", signals)
	}
}

func TestNecessityInertScriptStillYieldsNoDOMSignals(t *testing.T) {
	signals := signalsFor(t, `var x = 1 + 1; function f() { return x; }`)

	if len(signals) != 0 {
		t.Fatalf("an inert script should leave no signals, got %v", signals)
	}
}

// Liveness signals mark a script that left work behind for later
// (SignalGlobalDefine, SignalDeferredWork, SignalComponentDefine).
func TestNecessityLivenessSignals(t *testing.T) {
	cases := []struct {
		name   string
		source string
		want   Signal
	}{
		{
			name:   "installing a populated global is API surface",
			source: `window.mw = { loader: { implement: function () {} } };`,
			want:   SignalGlobalDefine,
		},
		{
			name:   "a populated callable counts too",
			source: `window.$ = function () {}; window.$.ajax = function () {};`,
			want:   SignalGlobalDefine,
		},
		{
			name:   "scheduling a callback defers work",
			source: `setTimeout(function () {}, 0);`,
			want:   SignalDeferredWork,
		},
		{
			name:   "an animation frame defers work",
			source: `requestAnimationFrame(function () {});`,
			want:   SignalDeferredWork,
		},
		{
			name:   "registering a component defers work",
			source: `customElements.define("x-thing", function () {});`,
			want:   SignalComponentDefine,
		},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			signals := signalsFor(t, testCase.source)
			if signals[testCase.want] == 0 {
				t.Fatalf("expected %s, got %v", testCase.want, signals)
			}
		})
	}
}

func TestNecessityBareDeclarationsAreNotAPISurface(t *testing.T) {
	// Top-level vars and functions create globals nothing builds on; counting
	// them would make the signal fire for nearly every script.
	for _, source := range []string{
		`var total = 1 + 1;`,
		`function helper() { return 1; }`,
		`window.flag = true;`,
		`window.empty = {};`,
	} {
		signals := signalsFor(t, source)
		if signals[SignalGlobalDefine] != 0 {
			t.Errorf("%q should not read as installed API surface, got %v", source, signals)
		}
	}
}

func TestNecessityDeferredModuleRegistrationIsObserved(t *testing.T) {
	// A bundle that installs a loader and registers modules with it makes
	// only userland calls; installing the global is the observable effect.
	signals := signalsFor(t, `
		window.mw = { loader: { implement: function () {} } };
		window.mw.loader.implement("jquery", function () {});
		window.mw.loader.implement("mediawiki.base", function () {});
	`)

	if signals[SignalGlobalDefine] == 0 {
		t.Fatalf("a script whose whole effect is registering modules must not look inert, got %v", signals)
	}
}
