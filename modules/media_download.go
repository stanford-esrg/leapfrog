package modules

import (
	"context"
	"fmt"
	"mime"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/lrstanley/go-ytdlp"
)

// MediaDownloadResult describes media extracted from a page (e.g. an
// embedded YouTube player).
type MediaDownloadResult struct {
	SourceURL   string // the page/embed URL that was probed
	ResolvedURL string // the extractor's reported final media URL, if any
	Title       string
	Ext         string
	ContentType string
	FilePath    string // downloaded file on disk, inside TmpDir
	TmpDir      string // the caller must remove it when done
	BodyBytes   int64
}

// MediaDownloader resolves a page or embed URL to downloaded media. An error
// means the URL is not extractable media and should be crawled as a page.
type MediaDownloader interface {
	Download(ctx context.Context, pageURL string) (*MediaDownloadResult, error)
}

// YtDlpMediaDownloader shells out to yt-dlp via lrstanley/go-ytdlp.
type YtDlpMediaDownloader struct {
	// Format is the yt-dlp format selector, capped at 720p by default.
	Format string

	// MaxFileSize bounds a single download (yt-dlp size string, e.g. "500M"),
	// so a livestream or huge file cannot stall a worker. Empty disables it.
	MaxFileSize string

	// Timeout bounds a single extraction+download attempt.
	Timeout time.Duration

	// MaxConcurrent bounds concurrent yt-dlp/ffmpeg processes, independent of
	// --workers. <= 0 defaults to 8.
	MaxConcurrent int

	installOnce sync.Once
	installErr  error
	semOnce     sync.Once
	sem         chan struct{}
}

// NewYtDlpMediaDownloader returns a downloader with default limits.
func NewYtDlpMediaDownloader() *YtDlpMediaDownloader {
	return &YtDlpMediaDownloader{
		Format:        "bestvideo[height<=720]+bestaudio/best[height<=720]/best",
		MaxFileSize:   "500M",
		Timeout:       120 * time.Second,
		MaxConcurrent: 8,
	}
}

func (d *YtDlpMediaDownloader) semaphore() chan struct{} {
	d.semOnce.Do(func() {
		n := d.MaxConcurrent
		if n <= 0 {
			n = 8
		}
		d.sem = make(chan struct{}, n)
	})
	return d.sem
}

// ensureInstalled makes sure a yt-dlp binary is available, downloading one
// on first use if needed. go-ytdlp's MustInstall panics on failure, hence
// the recover; the failure is sticky.
func (d *YtDlpMediaDownloader) ensureInstalled(ctx context.Context) error {
	d.installOnce.Do(func() {
		defer func() {
			if r := recover(); r != nil {
				d.installErr = fmt.Errorf("install yt-dlp: %v", r)
			}
		}()
		ytdlp.MustInstall(ctx, nil)
	})
	return d.installErr
}

// Download runs yt-dlp on pageURL, saving one item (never a playlist) into a
// new temporary directory. Any yt-dlp failure, including a URL it has no
// extractor for, is returned as an error.
func (d *YtDlpMediaDownloader) Download(ctx context.Context, pageURL string) (*MediaDownloadResult, error) {
	if err := d.ensureInstalled(ctx); err != nil {
		return nil, err
	}

	sem := d.semaphore()
	select {
	case sem <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	defer func() { <-sem }()

	tmpDir, err := os.MkdirTemp("", "leapfrog-media-*")
	if err != nil {
		return nil, fmt.Errorf("create temp dir: %w", err)
	}

	timeout := d.Timeout
	if timeout <= 0 {
		timeout = 120 * time.Second
	}

	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	cmd := ytdlp.New().
		NoPlaylist().
		PrintJSON().
		Output(filepath.Join(tmpDir, "%(id)s.%(ext)s"))

	if d.Format != "" {
		cmd = cmd.Format(d.Format)
	}

	if d.MaxFileSize != "" {
		cmd = cmd.MaxFileSize(d.MaxFileSize)
	}

	result, err := cmd.Run(ctx, pageURL)
	if err != nil {
		os.RemoveAll(tmpDir)
		return nil, fmt.Errorf("yt-dlp: %w", err)
	}

	infos, err := result.GetExtractedInfo()
	if err != nil {
		os.RemoveAll(tmpDir)
		return nil, fmt.Errorf("yt-dlp: parse extracted info: %w", err)
	}

	if len(infos) == 0 {
		os.RemoveAll(tmpDir)
		return nil, fmt.Errorf("yt-dlp: no extracted info for %s", pageURL)
	}

	info := infos[0]

	if info.Filename == nil || *info.Filename == "" {
		os.RemoveAll(tmpDir)
		return nil, fmt.Errorf("yt-dlp: no downloaded file for %s", pageURL)
	}

	stat, err := os.Stat(*info.Filename)
	if err != nil {
		os.RemoveAll(tmpDir)
		return nil, fmt.Errorf("stat downloaded file: %w", err)
	}

	title := ""
	if info.Title != nil {
		title = *info.Title
	}

	resolvedURL := ""
	if info.URL != nil {
		resolvedURL = *info.URL
	}

	contentType := mime.TypeByExtension("." + info.Extension)
	if contentType == "" {
		contentType = "application/octet-stream"
	}

	return &MediaDownloadResult{
		SourceURL:   pageURL,
		ResolvedURL: resolvedURL,
		Title:       title,
		Ext:         info.Extension,
		ContentType: contentType,
		FilePath:    *info.Filename,
		TmpDir:      tmpDir,
		BodyBytes:   stat.Size(),
	}, nil
}
