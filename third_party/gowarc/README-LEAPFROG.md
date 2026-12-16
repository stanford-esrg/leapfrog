# Leapfrog fork

Local fork of github.com/internetarchive/gowarc v0.8.100, pulled in via a
`replace` directive in the root go.mod. Diverges from upstream as follows.

## Record trimming


- `dialer.go` (`writeWARCFromConnection`): drops the WARC "request" record
  from each batch before it's written, keeping only "response"/"revisit".
  Before dropping it, its `Referer` header (if any) is pulled out and
  stamped onto the paired kept record as a custom `WARC-Referer` header --
  cheap discovery-attribution info without keeping a whole extra record.
  The paired `WARC-Concurrent-To` reference is stripped from the kept record
  since its target no longer exists in the output.
- `dns.go` (`lookupIP`): no longer writes a WARC "resource" record
  (`dns:host?TYPE=...`) for every DNS resolution.

## The archive gate

Upstream writes each batch to the rotator from inside the connection's own
goroutine, so a response is archived before the caller has read its body. The
only pre-write hook upstream offers, `DiscardHook`, is called with a response
whose `Request` is nil and whose body cannot be consumed without corrupting
the payload digest, so it can see status, headers and size but neither the
target URI nor the content. That is not enough to decide archival on parsed
content.

The gate adds a per-request path for that decision. All of the new API lives
in one added file, so an upstream bump means re-copying that file plus
reapplying two small annotated edits in `dialer.go`.

- `archive_gate.go` (**new file**): `ContextKeyArchiveGate` /
  `WithArchiveGate` put a `chan *RecordBatch` on a request's context.
  `CustomHTTPClient.SubmitBatch` archives a gated batch,
  `CustomHTTPClient.DiscardBatch` releases one unwritten (closing its spooled
  content and any `FeedbackChan` waiter), `CustomHTTPClient.RegisterLocalDedupe`
  advertises a payload in the dedupe table after the fact, and
  `Record.PayloadReader` reads a record's payload with the HTTP header block
  skipped.
- `dialer.go` (`writeWARCFromConnection`, final submit): when the request
  carries a gate, the assembled batch goes to it instead of to
  `client.WARCWriter`, and `batchSent` is set so the batch's `FeedbackChan`
  stays the gate owner's to signal. A gate that cannot accept the batch right
  now falls through to the rotator rather than blocking -- the goroutine is
  tracked by `client.WaitGroup`, which `Close` waits on, so blocking on an
  absent consumer would hang shutdown.
- `dialer.go` (`writeWARCFromConnection`, per-record loop): local-dedupe
  registration is skipped for gated requests. A payload advertised before its
  record is archived can attract revisit records that end up pointing at a
  record that was subsequently dropped; the gate owner registers it via
  `RegisterLocalDedupe` once the record is actually written.

Behaviour is unchanged for requests without a gate, which is every request
unless the crawler is run with archival gating enabled.

## Payload digest reporting

The transport forces `Accept-Encoding: gzip, deflate` and the dialer
digests a response's body as transferred -- de-chunked but still
content-encoded -- so with `DecompressBody` the caller never sees the bytes
the record's `WARC-Payload-Digest` covers. A caller that digests the body it
read names a digest no record carries, and a revisit it writes against that
capture cannot be resolved (pywb matches revisits to originals by digest).

- `payload_digest.go` (**new file**): `PayloadDigestSink` and
  `WithPayloadDigestSink` put a sink on a request's context. The transport then
  wraps the transferred body, digests it as the caller reads it, and reports
  the digest once the body reaches EOF (`Close` drains up to 4 KiB, for a
  decompressor that stops at the end of its stream). `Digest(url)` returns ""
  for a body that was not read to the end or for a different request, such as
  a redirect hop.
- `digest.go`: `newDigester` factored out of `GetDigest`, so both produce the
  same digest from the same bytes.
- `transport.go`, `client.go`: the transport carries the client's
  `DigestAlgorithm` and wraps the body when the request has a sink.

Requests without a sink are unchanged.

To pick up an upstream version bump, re-copy the new version's source over
this directory and reapply the changes above (search for "Leapfrog fork" in
each file, and re-add `archive_gate.go` and `payload_digest.go`).

## No zstd

`transport.go`: the forced `Accept-Encoding` is `gzip, deflate`, not upstream's
`gzip, deflate, zstd`. Records keep a response's body as it was sent, and pywb
2.9 cannot decode zstd, so a page a server sent zstd-compressed would replay as
its compressed bytes shown as text. The decompressor for `DecompressBody` still
handles zstd, for a server that sends it unasked.

## Later error captures

Wayback replay looks a page up by its SURT key -- scheme, a leading `www.` and
the default port ignored -- and serves the latest capture. A site that starts
blocking a crawl partway through answers a page fetched again (on the way to
another URL, or under another spelling) with a redirect or an error, such as
a redirect to its captcha or a 429, and that capture then hides the good one.

- `shadowing.go` (**new file**): `dropShadowingRecords` remembers each URL
  (by `replayKey`, the SURT-like key) a 2xx response or revisit has been
  written for, and leaves out a later non-2xx one for it.
  `ShadowingDropped` counts what it left out. A non-2xx capture before any
  good one is written, and so is a later 2xx, so the good capture ends up
  latest.
- `dialer.go` (`writeWARCFromConnection`): calls it on the kept records after
  the request records are dropped; a batch left empty is not sent.
- `shadowing_test.go`: tests for both.

## Dialing without IPv6

- `dialer.go`: `ipv6Usable` checks once whether the host has any IPv6 route
  (a UDP "dial" sends nothing). Without one, `CustomDialContext` and
  `CustomDialTLSContext` make no IPv6 attempt when there is an IPv4 address.
  On a host without IPv6, every connection otherwise starts with an attempt
  that fails at once.
- `dialer.go` (`dialParallel`): when both attempts fail, the error is the IPv4
  one, with the IPv6 one after it (both wrapped). Upstream returns the IPv6
  error alone, which on such a host is always "network is unreachable" and
  hides why the dial really failed.

## Records with extra headers

- `record.go`: adds `WriteRecordWithHeaders`, which is `WriteRecord` plus a
  map of extra WARC headers; `WriteRecord` now calls it with none. Leapfrog
  uses it for records it writes itself rather than through the capturing
  client: hand-written "revisit" records (`WARC-Profile`,
  `WARC-Refers-To-*`) and the synthetic records for HTTP/2 and
  browser-fallback responses.
