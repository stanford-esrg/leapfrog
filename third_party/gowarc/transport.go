package warc

import (
	"compress/zlib"
	"crypto/tls"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	gzip "github.com/klauspost/compress/gzip"
	"github.com/klauspost/compress/zstd"
)

type customTransport struct {
	t               http.Transport
	decompressBody  bool
	digestAlgorithm DigestAlgorithm // Leapfrog fork: see payload_digest.go
}

type readerAndCloser struct {
	io.Reader
	io.Closer
}

type multiCloser struct {
	closers []io.Closer
}

func newMultiCloser(closers ...io.Closer) *multiCloser {
	return &multiCloser{closers: closers}
}

func (m *multiCloser) Close() error {
	var err error
	for _, closer := range m.closers {
		if e := closer.Close(); e != nil {
			err = errors.Join(err, e)
		}
	}
	return err
}

// CloseIdleConnections forwards to the underlying http.Transport. Without
// this, *customTransport only satisfies http.RoundTripper (via RoundTrip
// below) -- t.t is a named field, not embedded, so its CloseIdleConnections
// isn't promoted. http.Client.CloseIdleConnections type-asserts its
// transport against an interface requiring this exact method; without it,
// that assertion silently fails and CustomHTTPClient.Close's call to it is a
// no-op, leaving keep-alive connections open indefinitely (with
// IdleConnTimeout: -1, they never self-close either) and hanging Close's
// WaitGroup.Wait forever waiting on a connection nothing ever closes.
func (t *customTransport) CloseIdleConnections() {
	t.t.CloseIdleConnections()
}

func (t *customTransport) RoundTrip(req *http.Request) (resp *http.Response, err error) {
	req = req.Clone(req.Context())
	// Leapfrog fork: no zstd. Records keep the body as it was sent, and pywb
	// 2.9 cannot decode zstd, so a zstd response would replay as binary text.
	req.Header.Set("Accept-Encoding", "gzip, deflate")

	resp, err = t.t.RoundTrip(req)
	if err != nil {
		return resp, err
	}

	// Leapfrog fork: a caller that asked for the payload digest gets it digested here, below
	// any decompression, so it matches the dialer's (see payload_digest.go).
	if sink := payloadDigestSinkFrom(req.Context()); sink != nil {
		if hasher, render, digestErr := newDigester(t.digestAlgorithm); digestErr == nil {
			resp.Body = &digestingBody{
				ReadCloser: resp.Body,
				hasher:     hasher,
				render:     render,
				sink:       sink,
				url:        req.URL.String(),
			}
		}
	}

	// if the client have been created with decompressBody = true,
	// we decompress the resp.Body if we received a compressed body
	originalBody := resp.Body
	if t.decompressBody {
		switch strings.ToLower(resp.Header.Get("Content-Encoding")) {
		case "gzip":
			gzReader, err := gzip.NewReader(originalBody)
			if err != nil {
				originalBody.Close()
				return resp, err
			}
			resp.Body = &readerAndCloser{
				Reader: gzReader,
				Closer: newMultiCloser(originalBody, gzReader),
			}
		case "deflate":
			zlibReader, err := zlib.NewReader(originalBody)
			if err != nil {
				originalBody.Close()
				return resp, err
			}
			resp.Body = &readerAndCloser{
				Reader: zlibReader,
				Closer: newMultiCloser(originalBody, zlibReader),
			}
		case "zstd":
			zstdReader, err := zstd.NewReader(originalBody)
			if err != nil {
				originalBody.Close()
				return resp, err
			}
			zstdReaderCloser := zstdReader.IOReadCloser()
			resp.Body = &readerAndCloser{
				Reader: zstdReaderCloser,
				Closer: newMultiCloser(originalBody, zstdReaderCloser),
			}
		}
	}

	return resp, nil
}

func newCustomTransport(dialer *customDialer, decompressBody bool, TLSHandshakeTimeout time.Duration, digestAlgorithm DigestAlgorithm) (t *customTransport, err error) {
	t = new(customTransport)

	t.t = http.Transport{
		// configure HTTP transport
		Dial:           dialer.CustomDial,
		DialContext:    dialer.CustomDialContext,
		DialTLS:        dialer.CustomDialTLS,
		DialTLSContext: dialer.CustomDialTLSContext,

		// disable keep alive
		MaxConnsPerHost:       0,
		IdleConnTimeout:       -1,
		TLSHandshakeTimeout:   TLSHandshakeTimeout,
		ExpectContinueTimeout: 5 * time.Second,
		TLSNextProto:          make(map[string]func(authority string, c *tls.Conn) http.RoundTripper),
		DisableCompression:    true,
		ForceAttemptHTTP2:     false,
		MaxIdleConns:          -1,
		MaxIdleConnsPerHost:   -1,
		DisableKeepAlives:     true,
	}

	t.decompressBody = decompressBody
	t.digestAlgorithm = digestAlgorithm

	return t, nil
}
