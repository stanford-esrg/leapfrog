package warc

// Leapfrog fork: see README-LEAPFROG.md, "Later error captures".

import (
	"bufio"
	"net"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
)

// capturedOK holds, by replayKey, the URLs a 2xx response has been archived
// for in this process, and shadowingDropped counts the later non-2xx records
// for them that were not written.
var (
	capturedOK       sync.Map
	shadowingDropped atomic.Int64
)

// ShadowingDropped is how many records dropShadowingRecords left out.
func ShadowingDropped() int64 { return shadowingDropped.Load() }

// replayKey is a URL as a Wayback replay looks it up: pywb's SURT key ignores
// the scheme, a leading "www." and the default port, so http://x.com/ and
// https://www.x.com:443/ are one page to it, and it serves the latest capture
// of that page.
func replayKey(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	host := strings.ToLower(u.Hostname())
	host = strings.TrimPrefix(host, "www.")
	if port := u.Port(); port != "" && port != "80" && port != "443" {
		host = net.JoinHostPort(host, port)
	}
	key := host + u.EscapedPath()
	if u.RawQuery != "" {
		key += "?" + u.RawQuery
	}
	return key
}

// recordStatus is the HTTP status code at the start of a response or revisit
// record's block, or 0 when there is none to read.
func recordStatus(r *Record) int {
	if _, err := r.Content.Seek(0, 0); err != nil {
		return 0
	}
	line, _ := bufio.NewReader(r.Content).ReadString('\n')
	_, _ = r.Content.Seek(0, 0)
	fields := strings.Fields(line)
	if len(fields) < 2 || !strings.HasPrefix(fields[0], "HTTP/") {
		return 0
	}
	code := 0
	for _, c := range fields[1] {
		if c < '0' || c > '9' {
			return 0
		}
		code = code*10 + int(c-'0')
	}
	return code
}

// dropShadowingRecords leaves out a non-2xx response or revisit for a URL that
// already has a 2xx capture. Replay serves a page's latest capture, so a
// later redirect or error for it hides the good one: a site that starts
// blocking the crawl partway through may answer a page fetched again with a
// redirect to its captcha or a 429, and that capture would replace the 200
// from earlier at replay. A capture that comes after a non-2xx one is kept,
// so the good one ends up latest.
func dropShadowingRecords(records []*Record) []*Record {
	kept := records[:0]
	for _, r := range records {
		typ := r.Header.Get("WARC-Type")
		if typ != "response" && typ != "revisit" {
			kept = append(kept, r)
			continue
		}
		key := replayKey(r.Header.Get("WARC-Target-URI"))
		status := recordStatus(r)
		if key == "" || status == 0 {
			kept = append(kept, r)
			continue
		}
		if status >= 200 && status < 300 {
			capturedOK.Store(key, struct{}{})
			kept = append(kept, r)
			continue
		}
		if _, ok := capturedOK.Load(key); ok {
			shadowingDropped.Add(1)
			_ = r.Content.Close()
			continue
		}
		kept = append(kept, r)
	}
	return kept
}
