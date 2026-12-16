package modules

import "testing"

func TestMediaDownloaderSemaphoreRespectsMaxConcurrent(t *testing.T) {
	d := &YtDlpMediaDownloader{MaxConcurrent: 3}
	sem := d.semaphore()
	if cap(sem) != 3 {
		t.Fatalf("expected semaphore capacity 3, got %d", cap(sem))
	}
	if d.semaphore() != sem {
		t.Fatalf("semaphore() should return the same channel on repeated calls")
	}
}

func TestMediaDownloaderSemaphoreDefaultsWhenUnset(t *testing.T) {
	d := &YtDlpMediaDownloader{}
	sem := d.semaphore()
	if cap(sem) != 8 {
		t.Fatalf("expected default semaphore capacity 8, got %d", cap(sem))
	}
}

func TestMediaDownloaderSemaphoreBlocksBeyondCapacity(t *testing.T) {
	d := &YtDlpMediaDownloader{MaxConcurrent: 2}
	sem := d.semaphore()

	sem <- struct{}{}
	sem <- struct{}{}

	select {
	case sem <- struct{}{}:
		t.Fatalf("expected semaphore to block once at capacity")
	default:
	}
}
