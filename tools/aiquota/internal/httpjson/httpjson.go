// Package httpjson is a tiny read-only HTTP client shared by the network
// providers, mirroring QuotaList's JSONHTTPClient.swift + BoundedHTTPReader:
// centralize timeout, bounded body reads, status classification, Retry-After
// parsing and JSON decoding, leaving each provider to map the result onto a
// quota.Snapshot.
package httpjson

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/oyasmi/ai-skills/tools/aiquota/internal/config"
)

// DefaultMaxBytes caps HTTP response reads at 2 MiB, matching QuotaList's
// BoundedHTTPReader so a misbehaving endpoint cannot exhaust memory.
const DefaultMaxBytes int64 = 2 * 1024 * 1024

// MaxErrorBodyBytes caps retained non-2xx error bodies for structured error
// inspection (e.g. OAuth invalid_grant or UNSUPPORTED_CLIENT).
const MaxErrorBodyBytes = 64 * 1024

// Kind classifies why a fetch did not yield a valid payload, so providers can
// map it onto user-facing text.
type Kind int

const (
	KindSuccess   Kind = iota
	KindStatus         // non-2xx response
	KindNotJSON        // body wasn't valid JSON
	KindTooLarge       // response exceeded MaxBytes
	KindTransport      // request failed / no HTTP response
)

// Result is the outcome of one JSON request.
type Result struct {
	Kind       Kind
	StatusCode int
	Body       any    // decoded JSON on KindSuccess
	RawBody    []byte // raw bytes on KindSuccess (or bounded prefix on KindStatus)
	RetryAfter *time.Time
	Err        error
}

// RawResult is the outcome of one raw-body HTTP request.
type RawResult struct {
	Kind       Kind
	StatusCode int
	Data       []byte
	RetryAfter *time.Time
	Err        error
}

// Options configures optional client safeguards.
type Options struct {
	MaxBytes            int64
	CheckRedirect       func(req *http.Request, via []*http.Request) error
	LoopbackInsecureTLS bool // Only for 127.0.0.1 local RPC servers; also disables proxy.
}

// Client performs bounded GET/POST requests and optionally decodes JSON bodies.
type Client struct {
	HTTP     *http.Client
	Timeout  time.Duration
	MaxBytes int64
}

// New builds a client using `proxy` when `useProxy` is set and the proxy is
// fully configured, otherwise the default transport.
func New(proxy config.Proxy, useProxy bool, timeout time.Duration) *Client {
	return NewWithOptions(proxy, useProxy, timeout, Options{})
}

// NewWithOptions builds a client with custom safeguards (redirect guard,
// loopback self-signed TLS, custom response byte limit).
func NewWithOptions(proxy config.Proxy, useProxy bool, timeout time.Duration, opts Options) *Client {
	if timeout <= 0 {
		timeout = 8 * time.Second
	}
	maxBytes := opts.MaxBytes
	if maxBytes <= 0 {
		maxBytes = DefaultMaxBytes
	}

	transport := http.DefaultTransport.(*http.Transport).Clone()
	if opts.LoopbackInsecureTLS {
		transport.Proxy = nil
		transport.TLSClientConfig = &tls.Config{InsecureSkipVerify: true} //nolint:gosec // loopback-only local language server
	} else if useProxy && proxy.Usable() {
		if u, err := proxyURL(proxy); err == nil {
			transport.Proxy = http.ProxyURL(u)
		}
	}

	hc := &http.Client{
		Timeout:       timeout,
		Transport:     transport,
		CheckRedirect: opts.CheckRedirect,
		Jar:           nil,
	}
	return &Client{HTTP: hc, Timeout: timeout, MaxBytes: maxBytes}
}

func proxyURL(p config.Proxy) (*url.URL, error) {
	host, port, ok := p.ValidatedEndpoint()
	if !ok {
		return nil, errors.New("proxy not usable")
	}
	if strings.Contains(host, ":") && !strings.HasPrefix(host, "[") {
		host = "[" + host + "]"
	}
	return url.Parse(fmt.Sprintf("%s://%s:%d", p.Type, host, port))
}

// FetchRaw issues one HTTP request and reads up to c.MaxBytes without decoding JSON.
func (c *Client) FetchRaw(ctx context.Context, method, rawURL string, headers map[string]string, body []byte) RawResult {
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, rawURL, reader)
	if err != nil {
		return RawResult{Kind: KindTransport, Err: err}
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}

	resp, err := c.HTTP.Do(req)
	if err != nil {
		return RawResult{Kind: KindTransport, Err: err}
	}
	defer resp.Body.Close()

	maxBytes := c.MaxBytes
	if maxBytes <= 0 {
		maxBytes = DefaultMaxBytes
	}
	if resp.ContentLength > maxBytes {
		return RawResult{Kind: KindTooLarge, StatusCode: resp.StatusCode}
	}

	data, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
	if err != nil {
		return RawResult{Kind: KindTransport, StatusCode: resp.StatusCode, Err: err}
	}
	if int64(len(data)) > maxBytes {
		return RawResult{Kind: KindTooLarge, StatusCode: resp.StatusCode}
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		res := RawResult{Kind: KindStatus, StatusCode: resp.StatusCode}
		if len(data) > MaxErrorBodyBytes {
			res.Data = data[:MaxErrorBodyBytes]
		} else {
			res.Data = data
		}
		if resp.StatusCode == http.StatusTooManyRequests {
			res.RetryAfter = parseRetryAfter(resp.Header.Get("Retry-After"))
		}
		return res
	}

	return RawResult{Kind: KindSuccess, StatusCode: resp.StatusCode, Data: data}
}

// Fetch issues one request and decodes a JSON body.
func (c *Client) Fetch(ctx context.Context, method, rawURL string, headers map[string]string, body []byte) Result {
	raw := c.FetchRaw(ctx, method, rawURL, headers, body)
	if raw.Kind != KindSuccess {
		return Result{
			Kind:       raw.Kind,
			StatusCode: raw.StatusCode,
			RawBody:    raw.Data,
			RetryAfter: raw.RetryAfter,
			Err:        raw.Err,
		}
	}

	var decoded any
	if err := json.Unmarshal(raw.Data, &decoded); err != nil {
		return Result{Kind: KindNotJSON, StatusCode: raw.StatusCode, RawBody: raw.Data, Err: err}
	}
	return Result{Kind: KindSuccess, StatusCode: raw.StatusCode, Body: decoded, RawBody: raw.Data}
}

// BlockCrossOriginRedirect returns a CheckRedirect hook that only permits
// redirects staying on the exact allowed HTTPS host (port 443).
func BlockCrossOriginRedirect(allowedHost string) func(*http.Request, []*http.Request) error {
	want := strings.ToLower(strings.TrimSpace(allowedHost))
	return func(req *http.Request, via []*http.Request) error {
		if len(via) >= 5 {
			return http.ErrUseLastResponse
		}
		if !AllowsOrigin(req.URL, want) {
			return http.ErrUseLastResponse
		}
		return nil
	}
}

// BlockAllRedirects stops all HTTP redirects.
func BlockAllRedirects(_ *http.Request, _ []*http.Request) error {
	return http.ErrUseLastResponse
}

// AllowsOrigin reports whether u is an https URL for allowedHost on port 443
// with no embedded userinfo.
func AllowsOrigin(u *url.URL, allowedHost string) bool {
	if u == nil {
		return false
	}
	if !strings.EqualFold(u.Scheme, "https") {
		return false
	}
	if !strings.EqualFold(u.Hostname(), allowedHost) {
		return false
	}
	if u.User != nil {
		return false
	}
	if port := u.Port(); port != "" && port != "443" {
		return false
	}
	return true
}

func parseRetryAfter(raw string) *time.Time {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	if secs, err := strconv.Atoi(raw); err == nil && secs >= 0 {
		t := time.Now().Add(time.Duration(secs) * time.Second)
		return &t
	}
	if t, err := http.ParseTime(raw); err == nil {
		return &t
	}
	return nil
}
