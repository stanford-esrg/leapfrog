package goja

import (
	"strings"
	"testing"
)

// Leapfrog fork: Annex B.3.5, see README-LEAPFROG.md.
func TestVarRedeclaringASimpleCatchParameter(t *testing.T) {
	const src = `
	function f() {
		var seen;
		try { throw 1 } catch (e) { var e = 2; seen = e }
		return [seen, e];
	}
	var r = f();
	r[0] === 2 && r[1] === undefined;
	`
	v, err := New().RunString(src)
	if err != nil {
		t.Fatalf("a var redeclaring a catch parameter should compile: %v", err)
	}
	if !v.ToBoolean() {
		t.Fatalf("the initializer should assign to the catch parameter, leaving the function's var undefined")
	}
}

func TestVarRedeclaringADestructuredCatchParameterIsStillAnError(t *testing.T) {
	if _, err := New().RunString(`try { throw {} } catch ({e}) { var e = 2 }`); err == nil {
		t.Fatalf("a var redeclaring a destructured catch parameter must stay a syntax error")
	}
}

// Leapfrog fork: Unicode property escapes, see README-LEAPFROG.md.
func TestUnicodePropertyEscapes(t *testing.T) {
	for _, src := range []string{
		`/\p{L}/u.test("a") && !/\p{L}/u.test("1")`,
		`/\P{L}/u.test("1") && !/\P{L}/u.test("a")`,
		`/^[\p{L}\p{N}]+/u.exec("ab12-")[0] === "ab12"`,
		`/\p{Letter}/u.test("é") && /\p{gc=Lu}/u.test("A") && !/\p{General_Category=Lu}/u.test("a")`,
		`/\p{Script=Greek}/u.test("α") && !/\p{sc=Greek}/u.test("a") && /\p{scx=Han}/u.test("漢")`,
		`/\p{ASCII}/u.test("a") && !/\p{ASCII}/u.test("é") && /\P{ASCII}/u.test("é") && /[\p{ASCII}]/u.test("a")`,
		`/\p{Any}/u.test("x")`,
		// Didomi's loader: the last of its checks for a modern browser.
		`new RegExp("\\p{L}", "u").test("a")`,
		// Without the u flag \p is a literal p.
		`/\p{L}/.test("p{L}") && !/\p{L}/.test("a")`,
		// A property RE2 lacks still compiles, as before the fork.
		`/\p{Emoji}/u instanceof RegExp`,
	} {
		v, err := New().RunString(src)
		if err != nil {
			t.Errorf("%s: %v", src, err)
		} else if !v.ToBoolean() {
			t.Errorf("%s: false", src)
		}
	}
}

// Leapfrog fork: a call with more arguments than V8 takes throws a RangeError
// a script can catch, instead of allocating them all.
func TestApplyWithTooManyArgumentsThrowsARangeError(t *testing.T) {
	v, err := New().RunString(`
		var caught = "";
		try { String.fromCharCode.apply(null, {length: 4294967295}); } catch (e) { caught = e.name; }
		var caught2 = "";
		try { Math.max.apply(null, new Array(300000)); } catch (e) { caught2 = e.name; }
		var fine = Math.max.apply(null, [1, 5, 3]);
		caught + "," + caught2 + "," + fine;
	`)
	if err != nil {
		t.Fatalf("%v", err)
	}
	if v.String() != "RangeError,RangeError,5" {
		t.Fatalf("got %q", v.String())
	}
}

// Leapfrog fork: the value stack stops at maxValueStack with a stack overflow
// -- which ends the script -- however a script tries to grow it (a spread
// call over a huge array is one way, too slow to drive here).
func TestValueStackStopsAtItsBound(t *testing.T) {
	defer func() {
		ex, ok := recover().(*StackOverflowError)
		if !ok {
			t.Fatalf("expand past maxValueStack should panic with *StackOverflowError")
		}
		if !strings.Contains(ex.Error(), "Maximum call stack size exceeded") {
			t.Fatalf("message %q", ex.Error())
		}
	}()
	var s valueStack
	s.expand(1000)
	if len(s) != 1001 {
		t.Fatalf("an ordinary expand gave length %d", len(s))
	}
	s.expand(maxValueStack)
}

// Leapfrog fork: instanceof a proxy, see README-LEAPFROG.md.
func TestInstanceofAProxiedFunction(t *testing.T) {
	vm := New()
	v, err := vm.RunString(`
		function N() {}
		var P = new Proxy(N, {});
		var Q = new Proxy(N, {get: function (target, key) { return key === "prototype" ? Object.prototype : target[key]; }});
		var notAFunction;
		try { ({}) instanceof new Proxy({}, {}); } catch (e) { notAFunction = e instanceof TypeError; }
		[new N() instanceof P, ({}) instanceof P, ({}) instanceof Q, notAFunction].join(",");
	`)
	if err != nil {
		t.Fatal(err)
	}
	if got := v.String(); got != "true,false,true,true" {
		t.Fatalf("instanceof a proxy: %s, want true,false,true,true", got)
	}
}

// Leapfrog fork: defaults inside a nested array binding pattern, see
// README-LEAPFROG.md.
func TestDefaultsInsideANestedArrayBindingPattern(t *testing.T) {
	for _, src := range []string{
		`const {c: [{t: s} = {t: 1}] = []} = {c: [{t: 5}]}; s === 5`,
		`const {c: [{t: s} = {t: 1}] = []} = {}; s === 1`,
		`const {c: [{t: s} = {t: 1}] = [undefined]} = {}; s === 1`,
		`let {props: {containers: [{theme: s} = {}] = []} = {}} = {props: {containers: [{theme: 2}]}}; s === 2`,
		`(function ({c: [{t: s} = {t: 3}] = [undefined]}) { return s === 3 })({})`,
	} {
		v, err := New().RunString(src)
		if err != nil {
			t.Fatalf("%s: %v", src, err)
		}
		if !v.ToBoolean() {
			t.Errorf("%s: wrong value", src)
		}
	}
}

// Leapfrog fork: a hyphen after \s in a character class, see
// README-LEAPFROG.md.
func TestHyphenAfterWhitespaceEscapeInAClass(t *testing.T) {
	const src = `
	var r = /[\s-()/.]+/g;
	"(555) 123-4567".replace(r, "") === "5551234567" && /[\s-]/.test("-") && !/[\s-]/.test("x")
	`
	v, err := New().RunString(src)
	if err != nil {
		t.Fatal(err)
	}
	if !v.ToBoolean() {
		t.Fatal("wrong matches")
	}
}

// "[" is literal inside a JS class, so [[:blank:]] is the class {[ : b l a n k}
// followed by "]", not RE2's POSIX blank class (JW Player's URL pattern).
func TestBracketInsideAClassIsLiteral(t *testing.T) {
	const src = `
	var r = /^(a+)([).][[:blank:]])?$/;
	r.test("aaa") && r.test("aa.:]") && r.test("aa)[]") && !r.test("aa. ") && /[[]/.test("[") && /[a[\]]+/.test("[]a")
	`
	v, err := New().RunString(src)
	if err != nil {
		t.Fatal(err)
	}
	if !v.ToBoolean() {
		t.Fatal("wrong matches")
	}
}
