package modules

import "strings"

// resourceCapturingPatterns are lowercase substrings suggesting a script makes
// network calls, sets a fetching src/href, navigates or injects script. A
// page's JS session runs its scripts only up to the last one that matches
// (the execution closure; see computeExecutionClosure in jsengine), so this is
// a cheap heuristic that errs toward running ambiguous scripts.
var resourceCapturingPatterns = []string{
	"fetch(", "xmlhttprequest", "sendbeacon", "websocket", "eventsource",
	"import(", "appendchild", "createelement", ".src", ".href",
	"location", "history.pushstate",
	// jQuery's XHR wrappers, so a script whose only request is a call like
	// $.ajax(...) is not cut from the execution closure.
	".ajax(", ".getjson(", ".load(",
}

// IsResourceCapturing reports whether source matches any of
// resourceCapturingPatterns.
func IsResourceCapturing(source string) bool {
	return containsAny(strings.ToLower(source), resourceCapturingPatterns)
}
