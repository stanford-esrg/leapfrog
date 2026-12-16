package main

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"leapfrog/modules"
)

// progressInterval is how often the progress line is printed.
const progressInterval = 10 * time.Second

// progress prints a short, human-readable view of a crawl to the terminal
// while the full log goes to a file. A nil *progress is valid and prints
// nothing, which is the case when the full log itself goes to stdout.
type progress struct {
	out     io.Writer
	logPath string
	outDir  string
	start   time.Time

	mu    sync.Mutex
	queue *modules.CrawlQueue
	stop  chan struct{}
	done  chan struct{}
}

// openLog decides where the full log goes. With --log-file, or when stdout
// is a terminal, it goes to a file and the terminal gets progress lines;
// otherwise (stdout redirected) it goes to stdout and there is no progress
// output.
func openLog(logFile, outDir string) (io.Writer, *os.File, *progress, error) {
	if logFile == "" && !stdoutIsTerminal() {
		return os.Stdout, nil, nil, nil
	}

	base := outDir
	if base == "" {
		base = "."
	}
	if logFile == "" {
		logFile = filepath.Join(base, "leapfrog-"+time.Now().UTC().Format("20060102T150405Z")+".log")
	}
	if dir := filepath.Dir(logFile); dir != "" {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, nil, nil, err
		}
	}
	f, err := os.OpenFile(logFile, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return nil, nil, nil, err
	}

	p := &progress{out: os.Stdout, logPath: logFile, outDir: base, start: time.Now()}
	return f, f, p, nil
}

func stdoutIsTerminal() bool {
	info, err := os.Stdout.Stat()
	return err == nil && info.Mode()&os.ModeCharDevice != 0
}

func (p *progress) printf(format string, args ...any) {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	fmt.Fprintf(p.out, format, args...)
}

// begin announces the crawl.
func (p *progress) begin(seeds int, timeLimit time.Duration) {
	limit := "no time limit"
	if timeLimit > 0 {
		limit = "time limit " + timeLimit.String()
	}
	p.printf("leapfrog: %d seed(s), %s\nfull log: %s\n\n", seeds, limit, p.logPathOrEmpty())
}

// seed reports one seed's fetch outcome.
func (p *progress) seed(meta modules.PageMetadata) {
	if meta.Error != nil {
		p.printf("ERR  %s  %v\n", meta.URL, meta.Error)
		return
	}
	p.printf("OK   %s  %s, %s\n", meta.URL, meta.Status, formatBytes(int64(meta.BodyBytes)))
}

// seedsPending reports seeds that are still being worked on after the first
// fetch.
func (p *progress) seedsPending(challenged, failed int) {
	if challenged > 0 {
		p.printf("     %d seed(s) served a bot challenge; trying the browser fallback\n", challenged)
	}
	if failed > 0 {
		p.printf("     %d seed(s) failed; retrying in the background\n", failed)
	}
}

// track starts the periodic progress line for queue.
func (p *progress) track(queue *modules.CrawlQueue) {
	if p == nil {
		return
	}
	p.mu.Lock()
	p.queue = queue
	p.stop = make(chan struct{})
	p.done = make(chan struct{})
	p.mu.Unlock()
	p.printf("\n")

	go func() {
		defer close(p.done)
		ticker := time.NewTicker(progressInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				p.printf("%s\n", p.line())
			case <-p.stop:
				return
			}
		}
	}()
}

// line is one progress snapshot.
func (p *progress) line() string {
	elapsed := time.Since(p.start).Round(time.Second)
	var parts []string
	if p.queue != nil {
		pages, resources, waiting := p.queue.Progress()
		parts = append(parts,
			"pages "+formatCount(pages),
			"resources "+formatCount(resources),
			"queued "+formatCount(waiting),
		)
	}
	parts = append(parts, "WARC "+formatBytes(warcBytes(p.outDir)))
	if challenges := modules.FallbackStats.Challenges.Load(); challenges > 0 {
		parts = append(parts, fmt.Sprintf("challenges solved %d/%d",
			modules.FallbackStats.Solved.Load(), challenges))
	}
	return fmt.Sprintf("[%s] %s", formatElapsed(elapsed), strings.Join(parts, " · "))
}

// finish stops the progress line and prints the outcome.
func (p *progress) finish(outcome string) {
	if p == nil {
		return
	}
	p.mu.Lock()
	stop, done := p.stop, p.done
	p.stop = nil
	p.mu.Unlock()
	if stop != nil {
		close(stop)
		<-done
	}
	p.printf("%s\n\n%s\nWARCs in %s\nfull log: %s\n", p.line(), outcome, p.outDir, p.logPathOrEmpty())
}

func (p *progress) logPathOrEmpty() string {
	if p == nil {
		return ""
	}
	return p.logPath
}

// warcBytes is the size of the WARC files written so far in dir, including
// the one still being written (gowarc gives it a .open suffix).
func warcBytes(dir string) int64 {
	matches, _ := filepath.Glob(filepath.Join(dir, "LEAPFROG-*.warc.gz*"))
	var total int64
	for _, m := range matches {
		if info, err := os.Stat(m); err == nil {
			total += info.Size()
		}
	}
	return total
}

func formatElapsed(d time.Duration) string {
	h := int(d.Hours())
	m := int(d.Minutes()) % 60
	s := int(d.Seconds()) % 60
	if h > 0 {
		return fmt.Sprintf("%d:%02d:%02d", h, m, s)
	}
	return fmt.Sprintf("%02d:%02d", m, s)
}

func formatCount(n int64) string {
	s := fmt.Sprintf("%d", n)
	if n < 0 {
		return s
	}
	var b strings.Builder
	for i, r := range s {
		if i > 0 && (len(s)-i)%3 == 0 {
			b.WriteByte(',')
		}
		b.WriteRune(r)
	}
	return b.String()
}

func formatBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	value, suffix := float64(n), ""
	for _, s := range []string{"KB", "MB", "GB", "TB"} {
		value /= unit
		suffix = s
		if value < unit {
			break
		}
	}
	return fmt.Sprintf("%.1f %s", value, suffix)
}
