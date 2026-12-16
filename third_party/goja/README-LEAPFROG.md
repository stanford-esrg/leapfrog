# Leapfrog fork

Local copy of github.com/dop251/goja v0.0.0-20260607120635-348e6bea910d, pulled
in via a `replace` directive in the root go.mod. Diverges from upstream as
follows.

## var redeclaring a catch parameter (Annex B.3.5)

Browsers accept a `var` in a catch block that redeclares the clause's own
parameter -- `try { ... } catch (e) { var e = new Error(); ... }` -- as
ECMAScript Annex B.3.5 allows when the parameter is a plain identifier. Upstream
rejects it at compile time with "Identifier 'e' has already been declared", so
the whole script never runs.

- `compiler.go`: `binding.isCatchParam`, set for a catch clause's parameter
  when it is not a destructuring pattern.
- `compiler_stmt.go`: `compileTryStatement` sets it; `checkVarConflict` lets a
  var through over such a binding. The var is still hoisted to the function,
  and its initializer assigns to the catch parameter, which is what the
  existing name lookup resolves inside the block -- the Annex B semantics.
  A destructuring parameter (`catch ({e}) { var e }`) stays an error, as in
  browsers.
- `compiler_leapfrog_test.go`: tests for both.

## Unicode property escapes (`\p{...}`)

With the `u` flag, browsers match `\p{L}`, `\P{Script=Greek}` and the like
against Unicode properties. Upstream's translation to RE2 unescaped `\p` to a
literal `p` like any other letter, so `/\p{L}/u.test("a")` was false. Feature
tests built on it then said "old browser": Didomi's consent loader checks it
last before choosing its modern build, and leapfrog fetched the legacy one
where Chrome fetches the modern.

- `parser/regexp.go`: `scanEscape` hands `\p`/`\P` under the `u` flag to
  `scanUnicodeProperty`, which writes the RE2 class for a General_Category
  value (short or long name, alone or as `gc=`/`General_Category=`), a script
  as `sc=`/`Script=` (`scx=`/`Script_Extensions=` approximated by the script),
  `Any` or `ASCII`. Any other property, and `\p` without the `u` flag, keeps
  upstream's literal-`p` behaviour, so a pattern that compiled before still
  compiles.
- `compiler_leapfrog_test.go`: `TestUnicodePropertyEscapes`.

## Bounded argument lists and value stack

A single page script can grow a runtime's value stack until it exhausts the
crawler's memory: upstream bounds call depth (`SetMaxCallStackSize`) but not
how many values a call pushes, and `createListFromArrayLike` allocates an
array-like's whole `length` up front.

- `builtin_function.go`: `createListFromArrayLike` (behind `apply`,
  `Reflect.apply`, `Reflect.construct`) throws `RangeError: Maximum call stack
  size exceeded` past `maxApplyArguments` (2^17), as V8 does at about 120,000.
  It is catchable, as in Chrome, so a script's chunked fallback still runs.
- `vm.go`: `valueStack.expand` panics with `*StackOverflowError` past
  `maxValueStack` (2^24 values, 256 MB) -- the backstop for any other way to
  grow the stack, such as a spread call over a huge array.
- `compiler_leapfrog_test.go`: `TestApplyWithTooManyArgumentsThrowsARangeError`,
  `TestValueStackStopsAtItsBound`.

## instanceof a proxied function

`x instanceof P`, where `P` is a Proxy of a function, threw "Expecting a
function in instanceof check": `Function.prototype[Symbol.hasInstance]` saw a
callable object and called its `hasInstance`, which the proxy type did not
have. url-search-params-polyfill replaces `URLSearchParams` with exactly such
a proxy.

- `proxy.go`: `proxyObject.hasInstance` is OrdinaryHasInstance for a callable
  proxy, reading `prototype` through the proxy's traps as the spec does; a
  proxy of a non-callable target still throws a TypeError.
- `compiler_leapfrog_test.go`: `TestInstanceofAProxiedFunction`.

## Defaults inside a nested array binding pattern

`const {c: [{t: s} = {}] = []} = {}` -- an array pattern with a default, whose
element has a default, inside an object binding pattern -- failed to parse with
"Invalid destructuring binding target", though browsers accept it. The inner
array is first parsed as an assignment pattern; converting it to a binding
pattern passed each element to `reinterpretAsDestructBindingTarget`, which has
no case for an element with a default, so a bundle containing one did not run
at all.

- `parser/expression.go`: `reinterpretArrayAssignPatternAsBinding` converts
  elements with `reinterpretAsBindingElement`, as
  `reinterpretArrayObjectPatternAsBinding` already does for object values.
- `compiler_leapfrog_test.go`: `TestDefaultsInsideANestedArrayBindingPattern`.

## A hyphen after `\s` in a character class

`/[\s-()/.]/` -- Google's gtag.js has one -- failed to compile: the translation
to RE2 expands `\s` in a class to the whitespace characters themselves, ending
in `\ufeff`, so RE2 read `\ufeff-(` as a reversed range. In JS a hyphen after a
class escape is literal.

- `parser/regexp.go`: `scanEscape` escapes a hyphen that follows `\s` in a class.
- `compiler_leapfrog_test.go`: `TestHyphenAfterWhitespaceEscapeInAClass`.


## `[` inside a character class

`/[).][[:blank:]]/` -- JW Player's URL pattern has one -- failed to compile. In
JS a `[` inside a class is literal, but RE2 reads `[:` there as the start of a
POSIX class such as `[:blank:]`.

- `parser/regexp.go`: `scanBracket` writes a `[` inside a class as `\[`.
- `parser/regexp_test.go`: the upstream expectation for `[[]` is now `[\[]`
  (same meaning).
- `compiler_leapfrog_test.go`: `TestBracketInsideAClassIsLiteral`.
