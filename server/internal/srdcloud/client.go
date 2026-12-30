// Package srdcloud provides an outbound HTTP client for the srdcloud
// (研发云) capability-open platform APIs.
//
// Authentication follows the platform's external-account signature scheme
// (verified live against https://www.srdcloud.cn/api/aebackend/...):
//
//	authorization = base64(lowercase-hex(SHA256(account + "," + time-stamp + "," + secret)))
//
// Every request carries the three headers below. The timestamp is unix
// seconds and is the exact value fed into the signature:
//
//	account:       the external account name
//	time-stamp:    unix seconds at signing time
//	authorization: the base64 signature above
//
// Credentials are injected via environment variables (SRDCLOUD_ACCOUNT,
// SRDCLOUD_SECRET, SRDCLOUD_BASE_URL); see FromEnv. Secrets never appear in
// logs, metrics or error strings.
package srdcloud

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

const (
	// DefaultBaseURL is the production srdcloud origin used when
	// SRDCLOUD_BASE_URL is empty.
	DefaultBaseURL = "https://www.srdcloud.cn"

	defaultTimeout      = 35 * time.Second
	maxResponseBodySize = 4 << 20
)

var (
	// ErrDisabled is returned by Do when the client has no account or
	// secret configured. Callers treat it as "feature off", not an error
	// to surface to end users.
	ErrDisabled = errors.New("srdcloud outbound client is not configured")

	// ErrInvalidBaseURL marks a configured base URL that cannot be parsed
	// as an absolute http(s) URL.
	ErrInvalidBaseURL = errors.New("srdcloud base URL is invalid")
)

// Config configures an outbound client. Account and Secret are the
// external-account credentials; BaseURL defaults to DefaultBaseURL when
// empty. Timeout and HTTPClient fall back to a default 35s client.
type Config struct {
	BaseURL    string
	Account    string
	Secret     string
	Timeout    time.Duration
	HTTPClient *http.Client
}

// Client signs and sends outbound requests to the srdcloud platform. The
// zero value is not usable; construct via NewClient or FromEnv.
type Client struct {
	baseURL     string
	account     string
	secret      string
	httpClient  *http.Client
	clockOffset atomic.Int64
}

// NewClient normalizes cfg and returns a ready client. Missing credentials
// are kept (Do returns ErrDisabled) so wiring can happen before
// configuration is known.
func NewClient(cfg Config) *Client {
	baseURL := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	if baseURL == "" {
		baseURL = DefaultBaseURL
	}
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = defaultTimeout
	}
	httpClient := &http.Client{Timeout: timeout}
	if cfg.HTTPClient != nil {
		clone := *cfg.HTTPClient
		httpClient = &clone
	}
	// Requests carry the account signature, so they must not follow a
	// redirect to another URL.
	httpClient.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &Client{
		baseURL:    baseURL,
		account:    strings.TrimSpace(cfg.Account),
		secret:     strings.TrimSpace(cfg.Secret),
		httpClient: httpClient,
	}
}

// FromEnv builds a client from SRDCLOUD_ACCOUNT / SRDCLOUD_SECRET /
// SRDCLOUD_BASE_URL. With either credential missing it returns a disabled
// client whose Do calls fail with ErrDisabled; the base URL is optional and
// defaults to the production origin.
func FromEnv() *Client {
	return NewClient(Config{
		BaseURL: os.Getenv("SRDCLOUD_BASE_URL"),
		Account: os.Getenv("SRDCLOUD_ACCOUNT"),
		Secret:  os.Getenv("SRDCLOUD_SECRET"),
	})
}

// Enabled reports whether the client holds a full credential pair.
func (c *Client) Enabled() bool {
	return c != nil && c.account != "" && c.secret != ""
}

// Request is one signed outbound call. Path must start with "/".
type Request struct {
	Method string
	Path   string
	Query  url.Values
	Body   []byte
}

// Response is the bounded, fully-buffered reply to a Request.
type Response struct {
	StatusCode int
	Header     http.Header
	Body       []byte
}

// Do signs and sends req, returning the response with its body fully read
// (capped at maxResponseBodySize). It does not interpret status codes —
// callers decide how to map 4xx/5xx bodies to errors.
func (c *Client) Do(ctx context.Context, req Request) (*Response, error) {
	if c == nil || !c.Enabled() {
		return nil, ErrDisabled
	}

	base, err := url.Parse(c.baseURL)
	if err != nil || base.Scheme == "" || base.Host == "" {
		return nil, fmt.Errorf("%w: %s", ErrInvalidBaseURL, c.baseURL)
	}
	if !strings.HasPrefix(req.Path, "/") {
		return nil, fmt.Errorf("srdcloud request path must start with /: %s", req.Path)
	}

	method := strings.ToUpper(strings.TrimSpace(req.Method))
	if method == "" {
		method = http.MethodGet
	}
	u := *base
	u.Path = strings.TrimRight(base.Path, "/") + req.Path
	u.RawQuery = req.Query.Encode()

	var body io.Reader
	if len(req.Body) > 0 {
		body = bytes.NewReader(req.Body)
	}
	httpReq, err := http.NewRequestWithContext(ctx, method, u.String(), body)
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Accept", "application/json")
	if len(req.Body) > 0 {
		httpReq.Header.Set("Content-Type", "application/json")
	}
	timestamp := strconv.FormatInt(time.Now().Unix()+c.clockOffset.Load(), 10)
	httpReq.Header.Set("account", c.account)
	httpReq.Header.Set("time-stamp", timestamp)
	httpReq.Header.Set("authorization", SignAuthorization(c.account, timestamp, c.secret))

	resp, err := c.httpClient.Do(httpReq)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	data, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBodySize+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxResponseBodySize {
		return nil, fmt.Errorf("srdcloud response exceeds %d bytes", maxResponseBodySize)
	}
	return &Response{
		StatusCode: resp.StatusCode,
		Header:     resp.Header.Clone(),
		Body:       data,
	}, nil
}

// SignAuthorization implements the platform signature
// base64(lowercase-hex(SHA256(account + "," + time-stamp + "," + secret))).
// timestamp must already be the exact string sent in the time-stamp header
// (unix seconds).
func SignAuthorization(account, timestamp, secret string) string {
	sum := sha256.Sum256([]byte(account + "," + timestamp + "," + secret))
	return base64.StdEncoding.EncodeToString([]byte(hex.EncodeToString(sum[:])))
}
