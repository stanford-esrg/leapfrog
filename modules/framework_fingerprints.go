package modules

import (
	"bytes"
)

// fingerprintJQuery and the functions below guess, from markers in a page's
// HTML, whether it uses a client-side framework (or WordPress). They are
// heuristics: a page can use a framework without any marker in its HTML, and
// a marker can occasionally appear on a page that doesn't. The results fill
// PageMetadata.Frameworks through frameworkPossibilities in fetch.go; the
// seed planner groups seeds by them (see planner.go), and nothing else
// depends on them.

// fingerprintJQuery looks for jQuery's name as script files and inline code
// spell it.
func fingerprintJQuery(body []byte) bool {
	return bodyContainsAny(body, "jquery", "jQuery")
}

// fingerprintReact looks for React's DOM package, the attributes React adds
// to server-rendered markup, and the page data Next.js embeds.
func fingerprintReact(body []byte) bool {
	return bodyContainsAny(body, "react-dom", "data-reactroot", "data-reactid", "__NEXT_DATA__")
}

// fingerprintAngular looks for the version attribute Angular stamps on its
// root element and AngularJS's bootstrap attribute. The leading space keeps
// class names such as "loading-app" from matching.
func fingerprintAngular(body []byte) bool {
	return bodyContainsAny(body, ` ng-version="`, " ng-app", "data-ng-app")
}

// fingerprintVue looks for the attributes Vue adds to scoped and
// server-rendered markup, the state Nuxt embeds, and Vue's own script files.
func fingerprintVue(body []byte) bool {
	return bodyContainsAny(body, "data-v-", "data-server-rendered", "__NUXT__", "vue.min.js", "vue.runtime", "vue.global")
}

// fingerprintWP looks for WordPress's generator tag and its core script
// directory. A link to another site's uploads (/wp-content/) does not count.
func fingerprintWP(body []byte) bool {
	return bodyContainsAny(body, `content="WordPress`, "/wp-includes/")
}

// bodyContainsAny reports whether body contains any of the markers. Matching on
// bytes avoids copying the body into a string for each check.
func bodyContainsAny(body []byte, markers ...string) bool {
	for _, marker := range markers {
		if bytes.Contains(body, []byte(marker)) {
			return true
		}
	}
	return false
}
