// Command genchromenames writes two assets read from a real Chrome for
// package jsengine:
//
//   - assets/chrome_names.json, the property names Chrome exposes on the DOM
//     interfaces the engine stubs (see chromeHas);
//   - assets/chrome_globals.json, every interface object and namespace on
//     window with its parent, constructibility, members and constants, and
//     window's own accessors (see chromeGlobals).
//
// Run it with the Chrome version the crawler's user agent claims; the -chrome
// flag names the binary, /usr/bin/google-chrome by default:
//
//	go generate ./modules/jsengine
//
// Names are read from an empty https page Playwright serves itself, so nothing
// is fetched and [SecureContext] members are included.
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"

	"github.com/mxschmitt/playwright-go"
)

// collect runs in Chrome. tags is every element name in the HTML standard,
// plus the obsolete ones Chrome still gives an interface of their own.
const collect = `(tags) => {
	const iface = (o) => o.constructor.name;
	const out = {tags: {}, interfaces: {}};
	const roots = new Set(["HTMLElement", "HTMLUnknownElement", "Text", "Comment",
		"DocumentFragment", "ShadowRoot", "HTMLDocument"]);
	for (const tag of tags) {
		const name = iface(document.createElement(tag));
		if (name !== "HTMLElement") out.tags[tag] = name;
		roots.add(name);
	}
	// An <svg> in a page's HTML is parsed into the SVG namespace.
	out.tags.svg = iface(document.createElementNS("http://www.w3.org/2000/svg", "svg"));
	roots.add(out.tags.svg);
	for (const root of roots) {
		for (let proto = self[root].prototype; proto && proto !== Object.prototype;
			proto = Object.getPrototypeOf(proto)) {
			const name = iface(proto);
			if (out.interfaces[name]) break;
			const parent = Object.getPrototypeOf(proto);
			out.interfaces[name] = {
				parent: parent && parent !== Object.prototype ? iface(parent) : "",
				names: Object.getOwnPropertyNames(proto).sort(),
			};
		}
	}
	// Unforgeable members live on the instance, not the prototype.
	out.document = Object.getOwnPropertyNames(document).sort();
	out.console = Object.getOwnPropertyNames(console).sort();
	return out;
}`

// collectGlobals runs in Chrome and lists window's interface objects,
// namespaces (e.g. CSS) and callback interfaces (e.g. NodeFilter), with
// constants kept by value. An interface is constructible unless a no-argument
// construct throws "Illegal constructor".
const collectGlobals = `() => {
	const out = {}, namespaces = {};
	// window's own members: on the [Global] object itself, not a prototype.
	const windowMethods = [], windowAccessors = [];
	// A function's own length, name and prototype are not members; on a
	// prototype, length and name are (HTMLCollection's length, Attr's name).
	const functionOwn = new Set(["length", "name", "prototype", "arguments", "caller"]);
	const members = (o, constants) => {
		const methods = [], accessors = [];
		for (const key of Object.getOwnPropertyNames(o).sort()) {
			if (key === "constructor" || (typeof o === "function" && functionOwn.has(key))) continue;
			const d = Object.getOwnPropertyDescriptor(o, key);
			if (d.get || d.set) {
				accessors.push(key);
			} else if (["string", "boolean"].includes(typeof d.value) || Number.isFinite(d.value)) {
				constants[key] = d.value;
			} else {
				methods.push(key);
			}
		}
		return {methods: methods, accessors: accessors};
	};
	for (const name of Object.getOwnPropertyNames(window).sort()) {
		let value;
		try { value = window[name]; } catch (e) { continue; }
		if (!/^[A-Z]/.test(name)) {
			const d = Object.getOwnPropertyDescriptor(window, name);
			if (d.get || d.set) windowAccessors.push(name);
			else if (typeof d.value === "function") windowMethods.push(name);
			continue;
		}
		if (value && typeof value === "object" && Object.getPrototypeOf(value) === Object.prototype) {
			const constants = {};
			namespaces[name] = members(value, constants);
			namespaces[name].constants = constants;
			continue;
		}
		if (typeof value !== "function") continue;
		const proto = value.prototype;
		if (proto === undefined) {
			const constants = {};
			const statics = members(value, constants);
			out[name] = {parent: "", constructible: false, methods: [], accessors: [],
				statics: statics.methods.concat(statics.accessors), constants: constants, callback: true};
			continue;
		}
		if (!proto || typeof proto !== "object" || proto.constructor !== value) continue;
		let constructible = true;
		try { Reflect.construct(value, []); } catch (e) {
			constructible = !(e instanceof TypeError && /Illegal constructor/.test(e.message));
		}
		const parent = Object.getPrototypeOf(value);
		const constants = {};
		const own = members(proto, constants);
		const statics = members(value, constants);
		out[name] = {
			parent: parent && parent !== Function.prototype ? parent.name : "",
			constructible: constructible,
			methods: own.methods,
			accessors: own.accessors,
			statics: statics.methods.concat(statics.accessors),
			constants: constants,
		};
	}
	return {interfaces: out, namespaces: namespaces, window: {methods: windowMethods, accessors: windowAccessors}};
}`

// tags are the element names passed to collect.
var tags = []string{
	"a", "abbr", "address", "area", "article", "aside", "audio", "b", "base",
	"bdi", "bdo", "blockquote", "body", "br", "button", "canvas", "caption",
	"cite", "code", "col", "colgroup", "data", "datalist", "dd", "del",
	"details", "dfn", "dialog", "div", "dl", "dt", "em", "embed", "fieldset",
	"figcaption", "figure", "footer", "form", "h1", "h2", "h3", "h4", "h5",
	"h6", "head", "header", "hgroup", "hr", "html", "i", "iframe", "img",
	"input", "ins", "kbd", "label", "legend", "li", "link", "main", "map",
	"mark", "menu", "meta", "meter", "nav", "noscript", "object", "ol",
	"optgroup", "option", "output", "p", "picture", "pre", "progress", "q",
	"rp", "rt", "ruby", "s", "samp", "script", "search", "section", "select",
	"slot", "small", "source", "span", "strong", "style", "sub", "summary",
	"sup", "table", "tbody", "td", "template", "textarea", "tfoot", "th",
	"thead", "time", "title", "tr", "track", "u", "ul", "var", "video", "wbr",
	// Obsolete, but still parsed into interfaces of their own.
	"dir", "font", "frame", "frameset", "marquee", "param",
}

func main() {
	chrome := flag.String("chrome", "/usr/bin/google-chrome", "Chrome binary to read the names from")
	out := flag.String("out", "assets/chrome_names.json", "file to write")
	globalsOut := flag.String("globals", "assets/chrome_globals.json", "file to write the global interfaces to")
	flag.Parse()
	if err := run(*chrome, *out, *globalsOut); err != nil {
		fmt.Fprintln(os.Stderr, "genchromenames:", err)
		os.Exit(1)
	}
}

// run reads both assets from the Chrome binary at chrome and writes them to
// out and globalsOut, each stamped with the browser's version.
func run(chrome, out, globalsOut string) error {
	pw, err := playwright.Run()
	if err != nil {
		return fmt.Errorf("start playwright: %w", err)
	}
	defer pw.Stop()
	browser, err := pw.Chromium.Launch(playwright.BrowserTypeLaunchOptions{
		ExecutablePath: playwright.String(chrome),
		Headless:       playwright.Bool(true),
	})
	if err != nil {
		return fmt.Errorf("launch %s: %w", chrome, err)
	}
	defer browser.Close()
	page, err := browser.NewPage()
	if err != nil {
		return err
	}
	// The reserved .invalid domain never resolves; the route below serves the
	// page instead.
	const origin = "https://leapfrog.invalid/"
	err = page.Route(origin, func(route playwright.Route) {
		_ = route.Fulfill(playwright.RouteFulfillOptions{
			Status:      playwright.Int(200),
			ContentType: playwright.String("text/html"),
			Body:        "<!doctype html><title></title>",
		})
	})
	if err != nil {
		return err
	}
	if _, err := page.Goto(origin); err != nil {
		return err
	}
	if secure, err := page.Evaluate("isSecureContext"); err != nil || secure != true {
		return fmt.Errorf("%s is not a secure context (%v)", origin, err)
	}
	result, err := page.Evaluate(collect, tags)
	if err != nil {
		return err
	}
	names, ok := result.(map[string]interface{})
	if !ok {
		return fmt.Errorf("collect returned %T", result)
	}
	names["chrome"] = browser.Version()
	if err := writeJSON(out, names); err != nil {
		return err
	}

	result, err = page.Evaluate(collectGlobals)
	if err != nil {
		return err
	}
	globals, ok := result.(map[string]interface{})
	if !ok {
		return fmt.Errorf("collectGlobals returned %T", result)
	}
	globals["chrome"] = browser.Version()
	return writeJSON(globalsOut, globals)
}

func writeJSON(path string, value interface{}) error {
	data, err := json.MarshalIndent(value, "", "\t")
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(data, '\n'), 0o644)
}
