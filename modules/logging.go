package modules

import (
	"bufio"
	"io"
	"os"
	"sync"
	"time"
)

// AsyncWriter decouples concurrent crawl workers from a possibly slow sink.
// Writes to a shared *os.File serialize on the fd's lock, so one blocked
// write stalls every worker. AsyncWriter queues each write on a buffered
// channel and a single goroutine writes them through a bufio.Writer.
type AsyncWriter struct {
	lines  chan []byte
	done   chan struct{}
	mu     sync.RWMutex // guards closed against a concurrent Write
	closed bool
}

// NewAsyncWriter starts an AsyncWriter that writes to w. Up to queueSize
// writes can be queued before Write blocks.
func NewAsyncWriter(w io.Writer, queueSize int) *AsyncWriter {
	a := &AsyncWriter{
		lines: make(chan []byte, queueSize),
		done:  make(chan struct{}),
	}

	go a.run(w)

	return a
}

func (a *AsyncWriter) run(w io.Writer) {
	defer close(a.done)

	bw := bufio.NewWriterSize(w, 64*1024)
	// Flushing on a timer keeps the sink current without a write per line.
	ticker := time.NewTicker(200 * time.Millisecond)
	defer ticker.Stop()

	for {
		select {
		case p, ok := <-a.lines:
			if !ok {
				bw.Flush()
				return
			}
			bw.Write(p)

		case <-ticker.C:
			bw.Flush()
		}
	}
}

// Write implements io.Writer. It queues a copy of p without waiting for the
// underlying write. After Close it is a silent no-op, so a write racing a
// shutdown handler cannot panic on a closed channel.
func (a *AsyncWriter) Write(p []byte) (int, error) {
	a.mu.RLock()
	defer a.mu.RUnlock()

	if a.closed {
		return len(p), nil
	}

	buf := make([]byte, len(p))
	copy(buf, p)
	a.lines <- buf
	return len(p), nil
}

// Close drains the queue, flushes, and waits for the background goroutine to
// exit. Only the first call has an effect. Taking the write lock waits out
// in-flight Writes before the channel is closed.
func (a *AsyncWriter) Close() error {
	a.mu.Lock()
	if a.closed {
		a.mu.Unlock()
		return nil
	}
	a.closed = true
	a.mu.Unlock()

	close(a.lines)
	<-a.done
	return nil
}

// Stdout receives crawl progress lines. It defaults to os.Stdout; to use an
// AsyncWriter, replace it before starting any crawl workers.
var Stdout io.Writer = os.Stdout
