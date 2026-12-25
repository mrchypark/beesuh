package chatroom

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/klauspost/compress/zstd"
)

const (
	maxConditionalBodyBytes     = 8 << 20 // 8 MiB safety bound
	defaultConditionalTimeout   = 30 * time.Second
	maxTransportZstdWindowBytes = 8 << 20
	maxTransportZstdMemoryBytes = 16 << 20
)

// NewNegotiatedTransport wraps base so outbound requests advertise
// "Accept-Encoding: zstd, gzip" and responses compressed with a single zstd or
// gzip encoding are transparently decompressed.
func NewNegotiatedTransport(base http.RoundTripper) http.RoundTripper {
	if base == nil {
		base = http.DefaultTransport
	}
	return &negotiatedTransport{base: base}
}

type negotiatedTransport struct {
	base http.RoundTripper
}

func (t *negotiatedTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	clone := req.Clone(req.Context())
	if clone.Header.Get("Accept-Encoding") == "" {
		clone.Header.Set("Accept-Encoding", "zstd, gzip")
	}
	resp, err := t.base.RoundTrip(clone)
	if err != nil {
		return nil, err
	}
	// RFC 9110: HEAD, 204, and 304 responses carry no body even if
	// Content-Encoding is present from the represented resource.
	if req.Method == http.MethodHead || resp.StatusCode == http.StatusNoContent || resp.StatusCode == http.StatusNotModified {
		return resp, nil
	}
	var encodings []string
	for _, hdr := range resp.Header.Values("Content-Encoding") {
		for _, tok := range strings.Split(hdr, ",") {
			tok = strings.TrimSpace(strings.ToLower(tok))
			if tok != "" && tok != "identity" {
				encodings = append(encodings, tok)
			}
		}
	}
	if len(encodings) == 0 {
		return resp, nil
	}
	if len(encodings) > 1 {
		_ = resp.Body.Close()
		return nil, fmt.Errorf("chatroom: stacked Content-Encoding %q is not supported", strings.Join(encodings, ", "))
	}
	switch encodings[0] {
	case "zstd":
		dec, err := zstd.NewReader(resp.Body,
			zstd.WithDecoderMaxWindow(maxTransportZstdWindowBytes),
			zstd.WithDecoderMaxMemory(maxTransportZstdMemoryBytes),
			zstd.WithDecoderConcurrency(1),
		)
		if err != nil {
			_ = resp.Body.Close()
			return nil, err
		}
		resp.Body = &zstdReadCloser{dec: dec, raw: resp.Body}
		resp.Header.Del("Content-Encoding")
		resp.Header.Del("Content-Length")
		resp.ContentLength = -1
	case "gzip":
		gr, err := gzip.NewReader(resp.Body)
		if err != nil {
			_ = resp.Body.Close()
			return nil, err
		}
		resp.Body = &gzipReadCloser{gr: gr, raw: resp.Body}
		resp.Header.Del("Content-Encoding")
		resp.Header.Del("Content-Length")
		resp.ContentLength = -1
	default:
		_ = resp.Body.Close()
		return nil, fmt.Errorf("chatroom: unsupported Content-Encoding %q", encodings[0])
	}
	return resp, nil
}

type zstdReadCloser struct {
	dec *zstd.Decoder
	raw io.Closer
}

func (z *zstdReadCloser) Read(p []byte) (int, error) { return z.dec.Read(p) }
func (z *zstdReadCloser) Close() error {
	z.dec.Close()
	return z.raw.Close()
}

type gzipReadCloser struct {
	gr  *gzip.Reader
	raw io.Closer
}

func (g *gzipReadCloser) Read(p []byte) (int, error) { return g.gr.Read(p) }
func (g *gzipReadCloser) Close() error {
	err1 := g.gr.Close()
	err2 := g.raw.Close()
	if err1 != nil {
		return err1
	}
	return err2
}

// NewZstdPostRequest JSON-encodes payload and compresses it with a single
// Content-Encoding: zstd layer for bandwidth-efficient chat replies or writes.
func NewZstdPostRequest(ctx context.Context, url string, payload any) (*http.Request, error) {
	raw, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	enc, err := zstd.NewWriter(&buf)
	if err != nil {
		return nil, err
	}
	if _, err := enc.Write(raw); err != nil {
		_ = enc.Close()
		return nil, err
	}
	if err := enc.Close(); err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, &buf)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Content-Encoding", "zstd")
	return req, nil
}

// ConditionalGET performs a GET request with optional If-None-Match weak/strong
// ETag revalidation. On 304 Not Modified it returns (nil, nextETag, true, nil).
func ConditionalGET(ctx context.Context, client *http.Client, url, etag string) ([]byte, string, bool, error) {
	if client == nil {
		client = &http.Client{
			Timeout:   defaultConditionalTimeout,
			Transport: NewNegotiatedTransport(nil),
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, "", false, err
	}
	if etag != "" {
		req.Header.Set("If-None-Match", etag)
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, "", false, err
	}
	defer resp.Body.Close()
	nextETag := resp.Header.Get("ETag")
	if resp.StatusCode == http.StatusNotModified {
		if nextETag == "" {
			nextETag = etag
		}
		return nil, nextETag, true, nil
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, nextETag, false, fmt.Errorf("chatroom: unexpected HTTP status %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxConditionalBodyBytes+1))
	if err != nil {
		return nil, nextETag, false, err
	}
	if len(body) > maxConditionalBodyBytes {
		return nil, nextETag, false, errors.New("chatroom: response body exceeds 8 MiB limit")
	}
	return body, nextETag, false, nil
}
