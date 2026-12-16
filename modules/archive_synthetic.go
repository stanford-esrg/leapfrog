package modules

import (
	"bytes"
	"io"
	"time"
)

// Records that gowarc's wire tap (which records traffic straight off the
// connection) does not see, such as an HTTP/2 fetch or a browser-rendered
// page, are built here from PageMetadata. Wrapping them as
// PendingRecord/PendingRevisit puts them under the same dedupe ledger as
// gated captures. The raw HTTP message is rendered only in Submit, so a
// pending record costs nothing beyond the body the fetch already holds.

// revisitProfileIdenticalPayload is the WARC 1.1 WARC-Profile for a revisit
// whose payload has the same digest as its referent's.
const revisitProfileIdenticalPayload = "http://netpreserve.org/warc/1.1/revisit/identical-payload-digest"

// syntheticRecord is a response record built from a fetch's own metadata.
// target is its WARC-Target-URI, and headers are extra WARC headers to write
// with it.
type syntheticRecord struct {
	writer  WARCRecordWriter
	meta    PageMetadata
	target  string
	headers map[string]string
}

func (s *syntheticRecord) Submit() error {
	s.writer.WriteRecordWithHeaders(
		s.target,
		"response",
		"application/http; msgtype=response",
		s.headers,
		buildRawHTTPResponse(s.meta),
		nil,
	)
	return nil
}

// Discard is a no-op: the record exists only as metadata the fetch holds.
func (s *syntheticRecord) Discard() error { return nil }

func (s *syntheticRecord) PayloadBytes() int { return s.meta.BodyBytes }

// Referent has no record ID, since the WARC writer generates it; a revisit
// identifies its referent by target URI and date instead.
func (s *syntheticRecord) Referent() Referent {
	return Referent{TargetURI: s.target, Date: s.meta.FetchedAt}
}

func (s *syntheticRecord) PayloadReader() (io.Reader, error) {
	return bytes.NewReader(s.meta.Body), nil
}

// syntheticRevisit is a revisit record for a payload some other synthetic
// capture already holds.
type syntheticRevisit struct {
	writer  WARCRecordWriter
	meta    PageMetadata
	target  string
	headers map[string]string
	digest  string
}

func (s *syntheticRevisit) SubmitAs(ref Referent) error {
	headers := map[string]string{
		"WARC-Profile":              revisitProfileIdenticalPayload,
		"WARC-Refers-To-Target-URI": ref.TargetURI,
		"WARC-Payload-Digest":       s.digest,
	}

	if !ref.Date.IsZero() {
		headers["WARC-Refers-To-Date"] = ref.Date.UTC().Format(time.RFC3339Nano)
	}
	if ref.RecordID != "" {
		headers["WARC-Refers-To"] = "<urn:uuid:" + ref.RecordID + ">"
	}

	for key, value := range s.headers {
		headers[key] = value
	}

	s.writer.WriteRecordWithHeaders(
		s.target,
		"revisit",
		"application/http; msgtype=response",
		headers,
		buildRawRevisitHeaders(s.meta),
		nil,
	)

	return nil
}

// Promote writes this capture as a full response carrying payload, for when
// its referent was filtered out. The payload is identity-encoded, matching
// the header block, because synthetic records archive PageMetadata.Body.
func (s *syntheticRevisit) Promote(payload io.Reader, payloadBytes int) error {
	headers := map[string]string{
		"WARC-Payload-Digest": s.digest,
	}
	for key, value := range s.headers {
		headers[key] = value
	}

	block := promotedHeaderBlock([]byte(buildRawRevisitHeaders(s.meta)), payloadBytes)

	// WriteRecordWithHeaders takes a string or a reader, not both; stream the
	// payload rather than buffer it.
	s.writer.WriteRecordWithHeaders(
		s.target,
		"response",
		"application/http; msgtype=response",
		headers,
		"",
		io.MultiReader(bytes.NewReader(block), payload),
	)

	return nil
}

func (s *syntheticRevisit) Discard() error { return nil }

func (s *syntheticRevisit) Referent() Referent {
	return Referent{TargetURI: s.target, Date: s.meta.FetchedAt}
}
