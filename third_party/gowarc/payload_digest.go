package warc

import (
	"context"
	"hash"
	"io"
	"sync"
)

// PayloadDigestSink carries a response's WARC-Payload-Digest back to the
// caller that made the request. (leapfrog addition)
//
// The dialer digests a response's body as it was transferred -- de-chunked but
// still content-encoded -- and the transport forces Accept-Encoding: gzip,
// deflate, so for most responses that is not the body a DecompressBody
// client hands its caller. A caller that digests the body it read therefore
// names a digest no record in the archive carries, and any revisit it writes
// against that capture cannot be resolved (pywb matches revisits to originals
// by digest). Attaching a sink to the request makes the transport digest the
// transferred body the same way, alongside the caller's own read, so the
// caller can name the digest the record was written with.
type PayloadDigestSink struct {
	mu     sync.Mutex
	url    string
	digest string
}

// Digest returns the digest recorded for the response to url, or "" when the
// body was not read to its end (a truncated read, an error) or the sink saw a
// different request -- an intermediate redirect hop, say.
func (s *PayloadDigestSink) Digest(url string) string {
	if s == nil {
		return ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.url != url {
		return ""
	}
	return s.digest
}

func (s *PayloadDigestSink) set(url, digest string) {
	s.mu.Lock()
	s.url, s.digest = url, digest
	s.mu.Unlock()
}

type payloadDigestSinkKey struct{}

// WithPayloadDigestSink returns a context that asks the transport to report the
// response's payload digest into sink.
func WithPayloadDigestSink(ctx context.Context, sink *PayloadDigestSink) context.Context {
	return context.WithValue(ctx, payloadDigestSinkKey{}, sink)
}

func payloadDigestSinkFrom(ctx context.Context) *PayloadDigestSink {
	sink, _ := ctx.Value(payloadDigestSinkKey{}).(*PayloadDigestSink)
	return sink
}

// closeDrainLimit bounds how much of a body Close reads on the caller's
// behalf. A decompressor can stop at the end of its stream without reading the
// transfer to EOF (zlib does, after its checksum), so a few trailing bytes may
// be left; anything more means the caller stopped early, and the digest of a
// partial body would be wrong.
const closeDrainLimit = 4 << 10

// digestingBody digests the transferred body as it is read and reports the
// digest to its sink once the body has been read to EOF.
type digestingBody struct {
	io.ReadCloser
	hasher   hash.Hash
	render   func([]byte) string
	sink     *PayloadDigestSink
	url      string
	reported bool
}

func (b *digestingBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if n > 0 {
		b.hasher.Write(p[:n])
	}
	if err == io.EOF && !b.reported {
		b.reported = true
		b.sink.set(b.url, b.render(b.hasher.Sum(nil)))
	}
	return n, err
}

func (b *digestingBody) Close() error {
	if !b.reported {
		_, _ = io.Copy(io.Discard, io.LimitReader(b, closeDrainLimit))
	}
	return b.ReadCloser.Close()
}
