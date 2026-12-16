package modules

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestScriptHeadersAreSentExceptForbiddenOnes(t *testing.T) {
	var got http.Header
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Clone()
		if strings.Contains(r.Header.Get("Accept"), "application/json") {
			_, _ = w.Write([]byte(`{"country":"US"}`))
			return
		}
		_, _ = w.Write([]byte(`jsonFeed({"country":"US"});`))
	}))
	defer server.Close()

	env := newGatedFetchEnv(t)
	defer env.finish()
	fetcher := NewFetcher(env.client, nil, nil, nil, nil, nil)
	meta := fetcher.FetchForScript(server.URL+"/geo", CandidateOther, server.URL+"/", map[string]string{
		"accept": "application/json", "x-api-key": "k",
		"cookie": "stolen=1", "sec-fetch-mode": "navigate", "user-agent": "evil", "host": "elsewhere",
	})
	if string(meta.Body) != `{"country":"US"}` {
		t.Fatalf("body %q: the script's Accept header was not sent", meta.Body)
	}
	if got.Get("X-Api-Key") != "k" {
		t.Errorf("a custom header was dropped: %v", got)
	}
	if got.Get("Cookie") != "" || got.Get("Sec-Fetch-Mode") == "navigate" || got.Get("User-Agent") == "evil" {
		t.Errorf("a header browsers forbid scripts to set was sent: %v", got)
	}
	if plain := fetcher.Fetch(server.URL+"/geo", CandidateOther, ""); !strings.HasPrefix(string(plain.Body), "jsonFeed(") {
		t.Errorf("a fetch without script headers changed: %q", plain.Body)
	}
}
