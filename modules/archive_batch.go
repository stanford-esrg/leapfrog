package modules

import (
	"bytes"
	"fmt"
	"io"
	"strings"
	"time"

	warc "github.com/internetarchive/gowarc"
)

// WARCBatchArchiver is the part of the WARC client the gated record wrappers
// below need. Narrow so they can be tested without a WARC writer.
//
// SubmitBatch writes a batch to the WARCs and DiscardBatch releases it
// unwritten. RegisterLocalDedupe records that the record at targetURI holds
// payloadDigest, so gowarc turns later captures of that payload into revisits
// pointing at it.
type WARCBatchArchiver interface {
	SubmitBatch(batch *warc.RecordBatch) error
	DiscardBatch(batch *warc.RecordBatch) error
	RegisterLocalDedupe(payloadDigest, targetURI, recordID string, date time.Time, size int)
}

// maxHeaderBlockBytes caps how much of a revisit record is read while
// promoting it; a revisit holds only an HTTP header block.
const maxHeaderBlockBytes = 1 << 20

// gatedRecord adapts a gated batch holding a WARC "response" to
// PendingRecord. A gated batch is one gowarc handed to an archive gate (see
// ArchiveGating) instead of writing it. Submitting it archives the bytes
// gowarc captured.
type gatedRecord struct {
	archiver WARCBatchArchiver
	batch    *warc.RecordBatch
	record   *warc.Record

	payloadBytes int
}

func newGatedRecord(archiver WARCBatchArchiver, batch *warc.RecordBatch) (*gatedRecord, error) {
	record, err := soleRecord(batch)
	if err != nil {
		return nil, err
	}

	payloadBytes, err := record.PayloadLength()
	if err != nil {
		return nil, err
	}

	return &gatedRecord{
		archiver:     archiver,
		batch:        batch,
		record:       record,
		payloadBytes: int(payloadBytes),
	}, nil
}

func (g *gatedRecord) Submit() error {
	// Read before submitting: the writer pool then owns the record and
	// modifies its headers and content.
	referent := g.Referent()
	payloadDigest := g.record.Header.Get("WARC-Payload-Digest")

	if err := g.archiver.SubmitBatch(g.batch); err != nil {
		return err
	}

	// Register for dedupe only once the payload is archived;
	// writeWARCFromConnection skips this for gated requests.
	g.archiver.RegisterLocalDedupe(
		payloadDigest,
		referent.TargetURI,
		referent.RecordID,
		referent.Date,
		g.payloadBytes,
	)

	return nil
}

func (g *gatedRecord) Discard() error {
	return g.archiver.DiscardBatch(g.batch)
}

func (g *gatedRecord) PayloadBytes() int { return g.payloadBytes }

func (g *gatedRecord) Referent() Referent {
	return referentFor(g.record, g.batch)
}

func (g *gatedRecord) PayloadReader() (io.Reader, error) {
	return g.record.PayloadReader()
}

// gatedRevisit adapts a gated batch holding a WARC "revisit" to
// PendingRevisit.
type gatedRevisit struct {
	archiver WARCBatchArchiver
	batch    *warc.RecordBatch
	record   *warc.Record

	// tempDir is where a promoted record spools its content, so adopting a
	// large payload does not mean holding it in memory.
	tempDir string
}

func newGatedRevisit(archiver WARCBatchArchiver, batch *warc.RecordBatch, tempDir string) (*gatedRevisit, error) {
	record, err := soleRecord(batch)
	if err != nil {
		return nil, err
	}

	return &gatedRevisit{
		archiver: archiver,
		batch:    batch,
		record:   record,
		tempDir:  tempDir,
	}, nil
}

func (g *gatedRevisit) SubmitAs(ref Referent) error {
	// gowarc stamped these when it chose a referent, but a promotion may have
	// moved the payload; the ledger supplies the record actually archived.
	g.record.Header.Set("WARC-Refers-To-Target-URI", ref.TargetURI)

	if !ref.Date.IsZero() {
		g.record.Header.Set("WARC-Refers-To-Date", ref.Date.UTC().Format(time.RFC3339Nano))
	}

	if ref.RecordID != "" {
		g.record.Header.Set("WARC-Refers-To", "<urn:uuid:"+ref.RecordID+">")
	} else {
		g.record.Header.Del("WARC-Refers-To")
	}

	return g.archiver.SubmitBatch(g.batch)
}

// Promote replaces the revisit with a full response record (the revisit's
// own HTTP header block, re-framed for payload, followed by the payload) and
// submits it.
func (g *gatedRevisit) Promote(payload io.Reader, payloadBytes int) error {
	block, err := readHeaderBlock(g.record)
	if err != nil {
		return err
	}

	replacement := warc.NewRecord(g.tempDir, false)

	if _, err := replacement.Content.Write(promotedHeaderBlock(block, payloadBytes)); err != nil {
		replacement.Content.Close()
		return fmt.Errorf("promote: write header block: %w", err)
	}

	if _, err := io.Copy(replacement.Content, payload); err != nil {
		replacement.Content.Close()
		return fmt.Errorf("promote: copy payload: %w", err)
	}

	for key, value := range g.record.Header {
		replacement.Header.Set(key, value)
	}

	replacement.Header.Set("WARC-Type", "response")

	// A promoted record carries the payload itself, so nothing about it is a
	// reference to another capture any more.
	for _, key := range []string{
		"WARC-Profile",
		"WARC-Refers-To",
		"WARC-Refers-To-Target-URI",
		"WARC-Refers-To-Date",
		"WARC-Truncated",
	} {
		replacement.Header.Del(key)
	}

	// Writer.WriteRecord recomputes these when absent.
	replacement.Header.Del("Content-Length")
	replacement.Header.Del("WARC-Block-Digest")

	payloadDigest := g.record.Header.Get("WARC-Payload-Digest")

	if err := g.record.Content.Close(); err != nil {
		replacement.Content.Close()
		return fmt.Errorf("promote: close revisit content: %w", err)
	}

	g.batch.Records[0] = replacement
	g.record = replacement

	// Read before the submit, for the same reason as gatedRecord.Submit.
	referent := g.Referent()

	if err := g.archiver.SubmitBatch(g.batch); err != nil {
		return err
	}

	// This record now holds the payload, so later captures of it must point
	// here rather than at the capture that was dropped.
	g.archiver.RegisterLocalDedupe(
		payloadDigest,
		referent.TargetURI,
		referent.RecordID,
		referent.Date,
		payloadBytes,
	)

	return nil
}

func (g *gatedRevisit) Discard() error {
	return g.archiver.DiscardBatch(g.batch)
}

func (g *gatedRevisit) Referent() Referent {
	return referentFor(g.record, g.batch)
}

// soleRecord returns the batch's single record. Leapfrog's gowarc fork
// (third_party/gowarc) drops the "request" record before a batch leaves
// writeWARCFromConnection, so a gated batch holds exactly the response or
// revisit.
func soleRecord(batch *warc.RecordBatch) (*warc.Record, error) {
	if batch == nil {
		return nil, fmt.Errorf("gated batch is nil")
	}
	if len(batch.Records) != 1 {
		return nil, fmt.Errorf("gated batch holds %d records, want 1", len(batch.Records))
	}
	if batch.Records[0] == nil {
		return nil, fmt.Errorf("gated batch holds a nil record")
	}
	return batch.Records[0], nil
}

func referentFor(record *warc.Record, batch *warc.RecordBatch) Referent {
	return Referent{
		TargetURI: record.Header.Get("WARC-Target-URI"),
		Date:      captureTime(batch),
		RecordID:  bareRecordID(record.Header.Get("WARC-Record-ID")),
	}
}

// bareRecordID unwraps the "<urn:uuid:...>" form a WARC-Record-ID header
// carries. The dedupe table stores the bare UUID and re-wraps it when it
// writes a WARC-Refers-To header.
func bareRecordID(raw string) string {
	id := strings.TrimSuffix(strings.TrimPrefix(raw, "<"), ">")
	return strings.TrimPrefix(id, "urn:uuid:")
}

func captureTime(batch *warc.RecordBatch) time.Time {
	if batch == nil || batch.CaptureTime == "" {
		return time.Time{}
	}

	parsed, err := time.Parse(time.RFC3339Nano, batch.CaptureTime)
	if err != nil {
		return time.Time{}
	}

	return parsed
}

// readHeaderBlock reads a revisit record's content, which is the HTTP header
// block of the response it stands in for and nothing else.
func readHeaderBlock(record *warc.Record) ([]byte, error) {
	if _, err := record.Content.Seek(0, io.SeekStart); err != nil {
		return nil, fmt.Errorf("promote: rewind revisit content: %w", err)
	}

	block, err := io.ReadAll(io.LimitReader(record.Content, maxHeaderBlockBytes+1))
	if err != nil {
		return nil, fmt.Errorf("promote: read revisit content: %w", err)
	}
	if len(block) > maxHeaderBlockBytes {
		return nil, fmt.Errorf("promote: revisit header block exceeds %d bytes", maxHeaderBlockBytes)
	}

	return block, nil
}

// promotedHeaderBlock rewrites a captured HTTP header block for the adopted
// payload: the framing headers (Content-Length, Transfer-Encoding) are
// dropped and a Content-Length for the payload is appended. Lines
// are edited raw rather than re-rendered from an http.Header, preserving the
// server's header names and order.
func promotedHeaderBlock(block []byte, payloadBytes int) []byte {
	body := block
	if index := bytes.Index(block, []byte("\r\n\r\n")); index >= 0 {
		body = block[:index]
	}

	lines := strings.Split(string(body), "\r\n")

	var out strings.Builder

	for i, line := range lines {
		if i == 0 {
			// The status line, kept verbatim.
			out.WriteString(line)
			out.WriteString("\r\n")
			continue
		}

		if line == "" {
			continue
		}

		name, _, found := strings.Cut(line, ":")
		if found {
			switch strings.ToLower(strings.TrimSpace(name)) {
			case "content-length", "transfer-encoding":
				continue
			}
		}

		out.WriteString(line)
		out.WriteString("\r\n")
	}

	fmt.Fprintf(&out, "Content-Length: %d\r\n\r\n", payloadBytes)

	return []byte(out.String())
}
