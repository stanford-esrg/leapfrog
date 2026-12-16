package modules

import (
	"context"
	"crypto/tls"
	"fmt"
	"net"
	"net/http"
	"time"

	utls "github.com/refraction-networking/utls"
	"golang.org/x/net/http2"
)

// HTTP2Client performs requests over real HTTP/2 with a Chrome-like TLS
// ClientHello (via utls). gowarc's client offers only http/1.1 in ALPN,
// because its capture parses the wire bytes as HTTP/1.1, and a browser-like
// client that cannot speak HTTP/2 is itself a bot-detection signal.
// Responses bypass gowarc, so callers must write synthetic WARC records for
// them (see buildRawHTTPResponse).
type HTTP2Client struct {
	httpClient *http.Client
}

// NewHTTP2Client returns an HTTP2Client that keeps cookies in jar.
func NewHTTP2Client(jar http.CookieJar) *HTTP2Client {
	return &HTTP2Client{
		httpClient: &http.Client{
			Transport: &http2.Transport{
				DialTLSContext: dialUTLSH2,
			},
			Jar:     jar,
			Timeout: 45 * time.Second,
		},
	}
}

func (c *HTTP2Client) Do(req *http.Request) (*http.Response, error) {
	return c.httpClient.Do(req)
}

// dialUTLSH2 connects to addr and performs a Chrome-like TLS handshake. It
// fails unless the server negotiates h2, since the transport using it speaks
// only HTTP/2.
func dialUTLSH2(ctx context.Context, network, addr string, _ *tls.Config) (net.Conn, error) {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		host = addr
	}

	dialCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	rawConn, err := (&net.Dialer{}).DialContext(dialCtx, network, addr)
	if err != nil {
		return nil, fmt.Errorf("dial: %w", err)
	}

	uConn := utls.UClient(rawConn, &utls.Config{ServerName: host}, utls.HelloCustom)

	if err := uConn.ApplyPreset(chromeH2ClientHelloSpec()); err != nil {
		rawConn.Close()
		return nil, fmt.Errorf("apply tls spec: %w", err)
	}

	if err := uConn.HandshakeContext(dialCtx); err != nil {
		rawConn.Close()
		return nil, fmt.Errorf("tls handshake: %w", err)
	}

	if proto := uConn.ConnectionState().NegotiatedProtocol; proto != "h2" {
		uConn.Close()
		return nil, fmt.Errorf("server did not negotiate h2 (got %q)", proto)
	}

	return uConn, nil
}

// chromeH2ClientHelloSpec mirrors gowarc's Chrome parrot
// (third_party/gowarc/customTLSSpec.go) but keeps "h2" in ALPN and ALPS.
func chromeH2ClientHelloSpec() *utls.ClientHelloSpec {
	return &utls.ClientHelloSpec{
		CipherSuites: []uint16{
			utls.GREASE_PLACEHOLDER,
			utls.TLS_AES_128_GCM_SHA256,
			utls.TLS_AES_256_GCM_SHA384,
			utls.TLS_CHACHA20_POLY1305_SHA256,
			utls.TLS_ECDHE_ECDSA_WITH_AES_128_GCM_SHA256,
			utls.TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256,
			utls.TLS_ECDHE_ECDSA_WITH_AES_256_GCM_SHA384,
			utls.TLS_ECDHE_RSA_WITH_AES_256_GCM_SHA384,
			utls.TLS_ECDHE_ECDSA_WITH_CHACHA20_POLY1305,
			utls.TLS_ECDHE_RSA_WITH_CHACHA20_POLY1305,
			utls.TLS_ECDHE_RSA_WITH_AES_128_CBC_SHA,
			utls.TLS_ECDHE_RSA_WITH_AES_256_CBC_SHA,
			utls.TLS_RSA_WITH_AES_128_GCM_SHA256,
			utls.TLS_RSA_WITH_AES_256_GCM_SHA384,
			utls.TLS_RSA_WITH_AES_128_CBC_SHA,
			utls.TLS_RSA_WITH_AES_256_CBC_SHA,
		},
		CompressionMethods: []byte{
			0x00, // compressionNone
		},
		Extensions: utls.ShuffleChromeTLSExtensions([]utls.TLSExtension{
			&utls.UtlsGREASEExtension{},
			&utls.SNIExtension{},
			&utls.ExtendedMasterSecretExtension{},
			&utls.RenegotiationInfoExtension{Renegotiation: utls.RenegotiateOnceAsClient},
			&utls.SupportedCurvesExtension{Curves: []utls.CurveID{
				utls.GREASE_PLACEHOLDER,
				utls.X25519,
				utls.CurveP256,
				utls.CurveP384,
			}},
			&utls.SupportedPointsExtension{SupportedPoints: []byte{
				0x00, // pointFormatUncompressed
			}},
			&utls.SessionTicketExtension{},
			&utls.ALPNExtension{AlpnProtocols: []string{"h2", "http/1.1"}},
			&utls.StatusRequestExtension{},
			&utls.SignatureAlgorithmsExtension{SupportedSignatureAlgorithms: []utls.SignatureScheme{
				utls.ECDSAWithP256AndSHA256,
				utls.PSSWithSHA256,
				utls.PKCS1WithSHA256,
				utls.ECDSAWithP384AndSHA384,
				utls.PSSWithSHA384,
				utls.PKCS1WithSHA384,
				utls.PSSWithSHA512,
				utls.PKCS1WithSHA512,
			}},
			&utls.SCTExtension{},
			&utls.KeyShareExtension{KeyShares: []utls.KeyShare{
				{Group: utls.CurveID(utls.GREASE_PLACEHOLDER), Data: []byte{0}},
				{Group: utls.X25519},
			}},
			&utls.PSKKeyExchangeModesExtension{Modes: []uint8{
				utls.PskModeDHE,
			}},
			&utls.SupportedVersionsExtension{Versions: []uint16{
				utls.GREASE_PLACEHOLDER,
				utls.VersionTLS13,
				utls.VersionTLS12,
			}},
			&utls.UtlsCompressCertExtension{Algorithms: []utls.CertCompressionAlgo{
				utls.CertCompressionBrotli,
			}},
			&utls.ApplicationSettingsExtension{SupportedProtocols: []string{"h2"}},
			utls.BoringGREASEECH(),
			&utls.UtlsGREASEExtension{},
		}),
	}
}
