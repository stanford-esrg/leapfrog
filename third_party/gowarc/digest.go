package warc

import (
	"crypto/sha1"
	"crypto/sha256"
	"encoding/base32"
	"encoding/hex"
	"errors"
	"hash"
	"io"

	"github.com/zeebo/blake3"
)

type DigestAlgorithm int

const (
	SHA1 DigestAlgorithm = iota
	// According to IIPC, lowercase base 16 is the "popular" encoding for SHA256
	SHA256Base16
	SHA256Base32
	BLAKE3
)

var ErrUnknownDigestAlgorithm = errors.New("unknown digest algorithm")

func IsDigestSupported(algorithm string) bool {
	switch algorithm {
	case "sha1", "sha-1", "sha256", "sha-256", "blake3":
		return true
	default:
		return false
	}
}

func GetDigestFromPrefix(prefix string) DigestAlgorithm {
	switch prefix {
	case "sha1", "sha-1":
		return SHA1
	case "sha256", "sha-256":
		return SHA256Base16
	case "blake3":
		return BLAKE3
	default:
		return -1
	}
}

// Leapfrog fork: newDigester returns a hasher for digestAlgorithm and the function that
// renders its sum, so a digest computed incrementally (payload_digest.go)
// matches what GetDigest produces over the same bytes.
func newDigester(digestAlgorithm DigestAlgorithm) (hash.Hash, func([]byte) string, error) {
	switch digestAlgorithm {
	case SHA1:
		return sha1.New(), func(b []byte) string {
			return "sha1:" + base32.StdEncoding.EncodeToString(b)
		}, nil
	case SHA256Base16:
		return sha256.New(), func(b []byte) string {
			return "sha256:" + hex.EncodeToString(b)
		}, nil
	case SHA256Base32:
		return sha256.New(), func(b []byte) string {
			return "sha256:" + base32.StdEncoding.EncodeToString(b)
		}, nil
	case BLAKE3:
		return blake3.New(), func(b []byte) string {
			return "blake3:" + hex.EncodeToString(b)
		}, nil
	default:
		return nil, nil, ErrUnknownDigestAlgorithm
	}
}

func GetDigest(r io.Reader, digestAlgorithm DigestAlgorithm) (string, error) {
	hasher, render, err := newDigester(digestAlgorithm)
	if err != nil {
		return "", err
	}

	if _, err := io.Copy(hasher, r); err != nil {
		return "", err
	}

	return render(hasher.Sum(nil)), nil
}
