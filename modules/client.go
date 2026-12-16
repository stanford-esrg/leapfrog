package modules

import (
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	warc "github.com/internetarchive/gowarc" // forked locally, see third_party/gowarc/README-LEAPFROG.md
)

// HTTPDoer is the part of *http.Client the fetcher uses, so gowarc's client,
// the HTTP/2 client and plain clients in tests are interchangeable.
type HTTPDoer interface {
	Do(req *http.Request) (*http.Response, error)
}

// WARCRecordWriter writes a record into the WARC client's own rotator (the
// gowarc writer that starts a new WARC file as each fills), for content not
// obtained through the client's RoundTrip (e.g. a browser-rendered page).
type WARCRecordWriter interface {
	WriteRecord(WARCTargetURI, WARCType, contentType, payloadString string, payloadReader io.Reader)
	WriteRecordWithHeaders(WARCTargetURI, WARCType, contentType string, extraHeaders map[string]string, payloadString string, payloadReader io.Reader)
}

// WARCClientHandle bundles the WARC-writing client CreateWARCClient builds
// with the interfaces the fetcher and archive gating use to write records.
type WARCClientHandle struct {
	Client          HTTPDoer
	RevisitRecorder WARCRevisitRecorder
	RecordWriter    WARCRecordWriter

	// BatchArchiver writes, releases and dedupe-registers the record batches
	// the archive gate (see ArchiveGating) hands over, which gowarc has
	// already assembled.
	BatchArchiver WARCBatchArchiver

	// TempDir is where records spool, so large payloads (including one promoted
	// from a revisit) are not buffered in memory.
	TempDir string

	// Close flushes and closes every WARC writer; call it only after the
	// crawl workers have stopped.
	Close func()
}

// GOWARCRevisitRecorder writes revisit records for fetch-cache hits to WARC
// files of their own (prefix LEAPFROG-REVISIT).
type GOWARCRevisitRecorder struct {
	mu     sync.Mutex
	writer chan *warc.RecordBatch
	done   []chan bool
	closed bool
}

func NewGOWARCRevisitRecorder(settings *warc.RotatorSettings) (*GOWARCRevisitRecorder, error) {
	writer, done, err := settings.NewWARCRotator()
	if err != nil {
		return nil, fmt.Errorf("create revisit WARC rotator: %w", err)
	}

	return &GOWARCRevisitRecorder{
		writer: writer,
		done:   done,
	}, nil
}

// RecordRevisit writes a revisit record for currentURL pointing at the capture
// entry came from, and waits until it is written.
func (r *GOWARCRevisitRecorder) RecordRevisit(currentURL string, entry CacheEntry) error {
	if r == nil {
		return nil
	}

	record := warc.NewRecord("", false)

	record.Header.Set("WARC-Type", "revisit")
	record.Header.Set("WARC-Target-URI", currentURL)
	record.Header.Set("Content-Type", "application/http; msgtype=response")

	// The standard WARC revisit profile for a payload identical to the one
	// the referenced record holds.
	record.Header.Set(
		"WARC-Profile",
		"http://netpreserve.org/warc/1.0/revisit/identical-payload-digest",
	)

	if entry.WARCPayloadDigest != "" {
		record.Header.Set("WARC-Payload-Digest", entry.WARCPayloadDigest)
	}

	refersTo := entry.FinalURL
	if refersTo == "" {
		refersTo = entry.URL
	}
	if refersTo == "" {
		refersTo = currentURL
	}

	record.Header.Set("WARC-Refers-To-Target-URI", refersTo)

	if !entry.FetchedAt.IsZero() {
		record.Header.Set(
			"WARC-Refers-To-Date",
			entry.FetchedAt.UTC().Format(time.RFC3339Nano),
		)
	}

	writeRevisitHTTPHeaders(record, entry)

	batch := warc.NewRecordBatch(make(chan struct{}, 1))
	batch.Records = append(batch.Records, record)

	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return fmt.Errorf("revisit recorder already closed")
	}

	r.writer <- batch
	r.mu.Unlock()

	<-batch.FeedbackChan
	return nil
}

// writeRevisitHTTPHeaders writes the cached response's status line and
// headers as the revisit record's content; the payload itself is omitted.
func writeRevisitHTTPHeaders(record *warc.Record, entry CacheEntry) {
	status := entry.Status
	if status == "" {
		if entry.StatusCode != 0 {
			status = fmt.Sprintf("%d", entry.StatusCode)
		} else {
			status = "200 OK"
		}
	}

	fmt.Fprintf(record.Content, "HTTP/1.1 %s\r\n", status)

	for key, values := range entry.Headers {
		for _, value := range values {
			fmt.Fprintf(record.Content, "%s: %s\r\n", key, value)
		}
	}

	fmt.Fprint(record.Content, "\r\n")
}

// Close stops accepting revisits and waits for the rotator to finish writing.
// Later calls do nothing.
func (r *GOWARCRevisitRecorder) Close() {
	if r == nil {
		return
	}

	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return
	}

	r.closed = true
	close(r.writer)
	done := append([]chan bool(nil), r.done...)
	r.mu.Unlock()

	for _, doneChan := range done {
		<-doneChan
	}
}

// dnsServersFromEnv reads LEAPFROG_DNS_SERVERS, a comma-separated resolver
// list overriding /etc/resolv.conf; empty keeps resolv.conf. gowarc fails
// over and round-robins across multiple resolvers, whereas a single one
// (e.g. the systemd-resolved stub) can time out under many workers, and a
// timed-out lookup is a fetch error with no retry.
func dnsServersFromEnv() []string {
	raw := os.Getenv("LEAPFROG_DNS_SERVERS")
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	var out []string
	for _, part := range strings.Split(raw, ",") {
		if s := strings.TrimSpace(part); s != "" {
			out = append(out, s)
		}
	}
	return out
}

// CreateWARCClient builds the WARC-writing HTTP client. outDir is where both
// rotators write and where the spool directory is created; empty means the
// current working directory, which is gowarc's own default.
func CreateWARCClient(cookieJar http.CookieJar, outDir string) (*WARCClientHandle, error) {
	if outDir != "" {
		if err := os.MkdirAll(outDir, 0o755); err != nil {
			return nil, fmt.Errorf("create output directory: %w", err)
		}
	}

	rotatorSettings := &warc.RotatorSettings{
		OutputDirectory: outDir,
		WarcinfoContent: warc.Header{
			"software": "LeapfrogCrawler/0.1",
		},
		Prefix:      "LEAPFROG",
		Compression: "gzip",
		// Every fetch writes a record, and gowarc's writers share one channel
		// with a 1-slot buffer, each writing its own file. With a single
		// writer, a slow gzip/disk write blocks the whole worker pool, which
		// looks like a hang.
		WARCWriterPoolSize: 8,
	}

	dnsServers := dnsServersFromEnv()
	if len(dnsServers) > 0 {
		log.Printf("DNS: using %d resolver(s) from LEAPFROG_DNS_SERVERS: %s",
			len(dnsServers), strings.Join(dnsServers, ", "))
	}

	clientSettings := warc.HTTPClientSettings{
		RotatorSettings: rotatorSettings,
		TempDir:         filepath.Join(outDir, "tmp"),

		// Local dedupe only, with no CDX index server: gowarc writes a revisit
		// for a network fetch whose payload it has already written this run.
		// Cache hits are recorded by GOWARCRevisitRecorder below.
		DedupeOptions: warc.DedupeOptions{
			LocalDedupe:   true,
			CDXDedupe:     false,
			SizeThreshold: 1,
		},

		DialTimeout:           10 * time.Second,
		ResponseHeaderTimeout: 30 * time.Second,
		DNSServers:            dnsServers,
		DNSResolutionTimeout:  5 * time.Second,
		DNSRecordsTTL:         5 * time.Minute,
		DNSCacheSize:          10000,
		MaxReadBeforeTruncate: 50 * 1024 * 1024,
		DecompressBody:        true,
		FollowRedirects:       true,
		VerifyCerts:           false,

		// ResponseHeaderTimeout does not bound the body read. This idle-read
		// deadline is re-armed before every Read (see CustomConnection.Read in
		// gowarc/dialer.go), so only a connection silent for this long is cut,
		// not a slow but progressing download.
		ConnReadDeadline: 30 * time.Second,
	}

	client, err := warc.NewWARCWritingHTTPClient(clientSettings)
	if err != nil {
		return nil, fmt.Errorf("create WARC client: %w", err)
	}

	// Without a Jar, http.Client strips the Cookie header on cross-host
	// redirects (e.g. www.example.com -> example.com), dropping challenge
	// cookies such as cf_clearance; with one, cookies are derived per hop.
	client.Jar = cookieJar

	go func() {
		for err := range client.ErrChan {
			log.Printf("WARC writer error: %v", err.Err)
		}
	}()

	revisitRotatorSettings := &warc.RotatorSettings{
		OutputDirectory: outDir,
		WarcinfoContent: warc.Header{
			"software": "LeapfrogCrawler/0.1",
			"purpose":  "cache-hit revisit records",
		},
		Prefix:             "LEAPFROG-REVISIT",
		Compression:        "gzip",
		WARCWriterPoolSize: 1,
	}

	revisitRecorder, err := NewGOWARCRevisitRecorder(revisitRotatorSettings)
	if err != nil {
		client.Close()
		return nil, err
	}

	return &WARCClientHandle{
		Client:          client,
		RevisitRecorder: revisitRecorder,
		RecordWriter:    client,
		BatchArchiver:   client,
		TempDir:         clientSettings.TempDir,
		Close: func() {
			revisitRecorder.Close()
			client.Close()
		},
	}, nil
}
