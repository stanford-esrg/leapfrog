package modules

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"leapfrog/modules/jsengine"
)

// restoreUserAgent puts the package's identity back after a test changes it.
func restoreUserAgent(t *testing.T) {
	t.Helper()
	ua, hints, nav := UserAgent, clientHints, jsengine.NavigatorUserAgent
	t.Cleanup(func() { UserAgent, clientHints, jsengine.NavigatorUserAgent = ua, hints, nav })
}

func TestJobUserAgentIsReadFromTheYAML(t *testing.T) {
	path := filepath.Join(t.TempDir(), "job.yaml")
	const ua = "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/151.0.0.0 Safari/537.36"
	yaml := "id: t\nuser_agent: \"" + ua + "\"\nseeds:\n  - url: https://example.com\n"
	if err := os.WriteFile(path, []byte(yaml), 0o644); err != nil {
		t.Fatal(err)
	}
	job, err := ReadCrawlJobFromYAML(path, 1, nil)
	if err != nil {
		t.Fatalf("ReadCrawlJobFromYAML: %v", err)
	}
	if job.UserAgent != ua {
		t.Fatalf("user_agent %q, want %q", job.UserAgent, ua)
	}
}

func TestSetUserAgentReachesRequestsAndHints(t *testing.T) {
	restoreUserAgent(t)
	const ua = "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/151.0.0.0 Safari/537.36"
	SetUserAgent(ua)

	page, _ := http.NewRequest("GET", "https://example.com/", nil)
	SetDefaultHeaders(page)
	if got := page.Header.Get("User-Agent"); got != ua {
		t.Fatalf("page User-Agent %q", got)
	}
	if got := page.Header.Get("Sec-CH-UA"); got != `"Chromium";v="151", "Google Chrome";v="151", "Not-A.Brand";v="99"` {
		t.Fatalf("client hints must follow the configured Chrome version, got %q", got)
	}
	resource, _ := http.NewRequest("GET", "https://example.com/a.css", nil)
	SetResourceHeaders(resource, CandidateStylesheet, "https://example.com/")
	if got := resource.Header.Get("User-Agent"); got != ua {
		t.Fatalf("resource User-Agent %q", got)
	}
	if jsengine.NavigatorUserAgent != ua {
		t.Fatalf("navigator.userAgent %q", jsengine.NavigatorUserAgent)
	}

	// Only Chromium sends client hints.
	SetUserAgent("LeapfrogTest/0.1")
	other, _ := http.NewRequest("GET", "https://example.com/", nil)
	SetDefaultHeaders(other)
	if got := other.Header.Get("Sec-CH-UA"); got != "" {
		t.Fatalf("a non-Chrome user agent must not claim Chrome client hints, got %q", got)
	}

	// No user_agent in the job means the default identity, everywhere.
	SetUserAgent("")
	if UserAgent != DefaultUserAgent || jsengine.NavigatorUserAgent != DefaultUserAgent {
		t.Fatalf("an empty user_agent gave %q (navigator %q), want %q",
			UserAgent, jsengine.NavigatorUserAgent, DefaultUserAgent)
	}
	if clientHints != nil {
		t.Fatalf("the default user agent must not claim Chrome client hints")
	}
}

func TestJobAcceptLanguageIsReadFromTheYAML(t *testing.T) {
	path := filepath.Join(t.TempDir(), "job.yaml")
	yaml := "id: t\naccept_language: \"fr-FR,fr;q=0.9\"\nseeds:\n  - url: https://example.com\n"
	if err := os.WriteFile(path, []byte(yaml), 0o644); err != nil {
		t.Fatal(err)
	}
	job, err := ReadCrawlJobFromYAML(path, 1, nil)
	if err != nil {
		t.Fatalf("ReadCrawlJobFromYAML: %v", err)
	}
	if job.AcceptLanguage != "fr-FR,fr;q=0.9" {
		t.Fatalf("accept_language %q", job.AcceptLanguage)
	}
}

func TestAcceptLanguageReachesRequestsAndNavigator(t *testing.T) {
	lang, nav := AcceptLanguage, jsengine.NavigatorLanguages
	t.Cleanup(func() { AcceptLanguage, jsengine.NavigatorLanguages = lang, nav })

	// Chrome sends its language preference on every request, so the default
	// does too.
	page, _ := http.NewRequest("GET", "https://example.com/", nil)
	SetDefaultHeaders(page)
	resource, _ := http.NewRequest("GET", "https://example.com/a.js", nil)
	SetResourceHeaders(resource, CandidateScript, "https://example.com/")
	for _, req := range []*http.Request{page, resource} {
		if got := req.Header.Get("Accept-Language"); got != "en-US,en;q=0.9" {
			t.Fatalf("%s Accept-Language %q, want Chrome's", req.URL, got)
		}
	}

	SetAcceptLanguage("de-DE, de;q=0.9, *;q=0.5")
	page, _ = http.NewRequest("GET", "https://example.com/", nil)
	SetDefaultHeaders(page)
	if got := page.Header.Get("Accept-Language"); got != "de-DE, de;q=0.9, *;q=0.5" {
		t.Fatalf("configured Accept-Language not sent, got %q", got)
	}
	if got := strings.Join(jsengine.NavigatorLanguages, ","); got != "de-DE,de" {
		t.Fatalf("navigator.languages must follow the header, got %q", got)
	}

	SetAcceptLanguage("")
	if AcceptLanguage != "de-DE, de;q=0.9, *;q=0.5" {
		t.Fatalf("an empty accept_language changed the preference to %q", AcceptLanguage)
	}
}
