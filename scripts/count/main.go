// Command count reports how many pages and resources a crawl archived,
// read from its WARC files:
//
//   - a page is a distinct URL on a seed's site (the seed's host, ignoring
//     "www.") with a successful (2xx) HTML response record;
//   - a resource is a distinct URL with any other successful response
//     record, from any host. HTML from other sites, such as embedded frames,
//     counts as a resource.
//
// URLs stored only as revisit records (content identical to something
// already archived, stored by reference) are counted separately.
//
// Usage:
//
//	go run ./scripts/count --seeds examples/smoke.yaml out
package main

import (
	"bufio"
	"compress/gzip"
	"flag"
	"fmt"
	"io"
	"net/textproto"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"gopkg.in/yaml.v3"
)

// job is the part of a crawl job file that count reads.
type job struct {
	TimeLimit int `yaml:"time_limit"`
	Seeds     []struct {
		URL string `yaml:"url"`
	} `yaml:"seeds"`
}

// capture is what one WARC record says about its URL.
type capture struct {
	url     string
	revisit bool
	page    bool
	date    time.Time
}

func main() {
	seedsFile := flag.String("seeds", "", "the crawl job (YAML) whose seeds define each page's site")
	flag.Usage = func() {
		fmt.Fprintln(os.Stderr, "usage: count --seeds JOB.yaml OUT_DIR|FILE.warc.gz ...")
		flag.PrintDefaults()
	}
	flag.Parse()
	if *seedsFile == "" || flag.NArg() == 0 {
		flag.Usage()
		os.Exit(2)
	}

	raw, err := os.ReadFile(*seedsFile)
	if err != nil {
		fatal(err)
	}
	var j job
	if err := yaml.Unmarshal(raw, &j); err != nil {
		fatal(fmt.Errorf("%s: %w", *seedsFile, err))
	}
	sites := map[string]bool{}
	for _, s := range j.Seeds {
		sites[hostOf(s.URL)] = true
	}

	files, err := warcFiles(flag.Args())
	if err != nil {
		fatal(err)
	}
	if len(files) == 0 {
		fatal(fmt.Errorf("no .warc.gz files in %s", strings.Join(flag.Args(), " ")))
	}

	var (
		mu       sync.Mutex
		pages    = map[string]bool{} // url -> stored as a response (not only a revisit)
		resource = map[string]bool{}
		first    time.Time
		last     time.Time
		records  int
	)
	add := func(c capture) {
		mu.Lock()
		defer mu.Unlock()
		records++
		set := resource
		if c.page {
			set = pages
		}
		set[c.url] = set[c.url] || !c.revisit
		if !c.date.IsZero() {
			if first.IsZero() || c.date.Before(first) {
				first = c.date
			}
			if c.date.After(last) {
				last = c.date
			}
		}
	}

	var wg sync.WaitGroup
	next := make(chan string)
	for w := 0; w < runtime.NumCPU(); w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for path := range next {
				if err := readWARC(path, sites, add); err != nil {
					fmt.Fprintf(os.Stderr, "count: %s: %v (records before it are counted)\n", path, err)
				}
			}
		}()
	}
	for _, f := range files {
		next <- f
	}
	close(next)
	wg.Wait()

	split := func(set map[string]bool) (stored, revisitOnly int) {
		for _, response := range set {
			if response {
				stored++
			} else {
				revisitOnly++
			}
		}
		return
	}
	p, pr := split(pages)
	r, rr := split(resource)

	// Rates are over the time limit, or over the crawl's own span if it
	// finished well before the limit (or had none).
	span := last.Sub(first).Seconds()
	seconds := float64(j.TimeLimit)
	basis := fmt.Sprintf("the job's %d s time limit", j.TimeLimit)
	if seconds <= 0 || (span > 0 && span < 0.9*seconds) {
		seconds = span
		basis = fmt.Sprintf("the %.0f s between the first and last record", span)
	}
	var stored int64
	for _, f := range files {
		if info, err := os.Stat(f); err == nil {
			stored += info.Size()
		}
	}
	rate := func(n int) string {
		if seconds <= 0 {
			return ""
		}
		return fmt.Sprintf("  (%.1f per second)", float64(n)/seconds)
	}

	fmt.Printf("%d WARC files, %s successful response and revisit records\n", len(files), commas(records))
	fmt.Printf("pages      %10s%s\n", commas(p), rate(p))
	fmt.Printf("resources  %10s%s\n", commas(r), rate(r))
	fmt.Printf("stored only by reference (revisit records): %s pages, %s resources\n", commas(pr), commas(rr))
	perPage := ""
	if p > 0 {
		perPage = fmt.Sprintf(", %.0f KB per page", float64(stored)/float64(p)/1e3)
	}
	fmt.Printf("WARC bytes %10.1f MB%s\n", float64(stored)/1e6, perPage)
	if seconds > 0 {
		fmt.Printf("rates are over %s\n", basis)
	}
}

// readWARC calls add for every successful response or revisit record in a
// gzipped WARC file.
func readWARC(path string, sites map[string]bool, add func(capture)) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	gz, err := gzip.NewReader(bufio.NewReaderSize(f, 1<<20))
	if err != nil {
		return err
	}
	defer gz.Close()
	in := bufio.NewReaderSize(gz, 1<<16)
	tp := textproto.NewReader(in)

	for {
		// Records are separated by blank lines.
		line, err := tp.ReadLine()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		if line == "" {
			continue
		}
		if !strings.HasPrefix(line, "WARC/") {
			return fmt.Errorf("expected a WARC record, got %q", truncate(line))
		}
		header, err := tp.ReadMIMEHeader()
		if err != nil && len(header) == 0 {
			return err
		}
		length, err := strconv.ParseInt(header.Get("Content-Length"), 10, 64)
		if err != nil {
			return fmt.Errorf("record without a Content-Length")
		}
		block := io.LimitReader(in, length)

		typ := header.Get("WARC-Type")
		target := header.Get("WARC-Target-URI")
		if (typ == "response" || typ == "revisit") && strings.HasPrefix(target, "http") {
			status, contentType := httpHead(block)
			if status >= 200 && status < 300 {
				date, _ := time.Parse(time.RFC3339Nano, header.Get("WARC-Date"))
				html := strings.Contains(strings.ToLower(contentType), "html")
				add(capture{
					url:     target,
					revisit: typ == "revisit",
					page:    html && sites[hostOf(target)],
					date:    date,
				})
			}
		}
		if _, err := io.Copy(io.Discard, block); err != nil {
			return err
		}
	}
}

// httpHead reads the status code and Content-Type of the HTTP response at
// the start of a record block. It returns status 0 if there is none.
func httpHead(block io.Reader) (int, string) {
	tp := textproto.NewReader(bufio.NewReader(block))
	statusLine, err := tp.ReadLine()
	if err != nil {
		return 0, ""
	}
	fields := strings.Fields(statusLine)
	if len(fields) < 2 || !strings.HasPrefix(fields[0], "HTTP/") {
		return 0, ""
	}
	status, err := strconv.Atoi(fields[1])
	if err != nil {
		return 0, ""
	}
	header, _ := tp.ReadMIMEHeader()
	return status, header.Get("Content-Type")
}

// hostOf is the URL's lowercased host without a leading "www.", the same
// rule leapfrog uses to keep pages on a seed's site.
func hostOf(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil {
		return ""
	}
	return strings.TrimPrefix(strings.ToLower(u.Hostname()), "www.")
}

func warcFiles(args []string) ([]string, error) {
	var files []string
	for _, arg := range args {
		info, err := os.Stat(arg)
		if err != nil {
			return nil, err
		}
		if !info.IsDir() {
			files = append(files, arg)
			continue
		}
		matches, err := filepath.Glob(filepath.Join(arg, "*.warc.gz"))
		if err != nil {
			return nil, err
		}
		files = append(files, matches...)
	}
	return files, nil
}

func commas(n int) string {
	s := strconv.Itoa(n)
	for i := len(s) - 3; i > 0; i -= 3 {
		s = s[:i] + "," + s[i:]
	}
	return s
}

func truncate(s string) string {
	if len(s) > 60 {
		return s[:60] + "..."
	}
	return s
}

func fatal(err error) {
	fmt.Fprintln(os.Stderr, "count:", err)
	os.Exit(1)
}
