package srdcloud

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
)

func TestSignAuthorizationKnownVector(t *testing.T) {
	// Expected values computed independently with Python's hashlib:
	//   payload = "account-1,1730000000,secret-1"
	//   hex     = sha256(payload).hexdigest()  (lowercase)
	//   auth    = base64(hex)
	const (
		account   = "account-1"
		timestamp = "1730000000"
		secret    = "secret-1"
		wantAuth  = "MWEyZTYzNDI2MWQ4YzI5OTlkNmI4Y2M3NzI1MTBkZWUzN2U4ZjhiOWMxZTkyNmY3M2Y3ZTEyYzkyYTA5MDlmNQ=="
	)
	if got := SignAuthorization(account, timestamp, secret); got != wantAuth {
		t.Fatalf("SignAuthorization() = %q, want %q", got, wantAuth)
	}
}

func TestNewClientDefaults(t *testing.T) {
	c := NewClient(Config{Account: "a", Secret: "s"})
	if c.baseURL != DefaultBaseURL {
		t.Errorf("baseURL = %q, want %q", c.baseURL, DefaultBaseURL)
	}
	if !c.Enabled() {
		t.Error("client with account+secret should be enabled")
	}
	if c.httpClient.Timeout != defaultTimeout {
		t.Errorf("timeout = %v, want %v", c.httpClient.Timeout, defaultTimeout)
	}

	trailing := NewClient(Config{BaseURL: "https://example.com/", Account: "a", Secret: "s"})
	if trailing.baseURL != "https://example.com" {
		t.Errorf("trailing-slash baseURL = %q", trailing.baseURL)
	}

	missing := NewClient(Config{Account: "a"})
	if missing.Enabled() {
		t.Error("client without secret must be disabled")
	}
}

func TestFromEnv(t *testing.T) {
	t.Setenv("SRDCLOUD_ACCOUNT", "env-account")
	t.Setenv("SRDCLOUD_SECRET", "env-secret")
	t.Setenv("SRDCLOUD_BASE_URL", "https://env.example.com/")
	c := FromEnv()
	if !c.Enabled() {
		t.Fatal("FromEnv client should be enabled with both credentials set")
	}
	if c.baseURL != "https://env.example.com" {
		t.Errorf("baseURL = %q", c.baseURL)
	}
	if c.account != "env-account" || c.secret != "env-secret" {
		t.Errorf("credentials = %q/%q", c.account, c.secret)
	}

	t.Setenv("SRDCLOUD_ACCOUNT", "")
	t.Setenv("SRDCLOUD_SECRET", "")
	t.Setenv("SRDCLOUD_BASE_URL", "")
	d := FromEnv()
	if d.Enabled() {
		t.Error("FromEnv without credentials must stay disabled")
	}
	if d.baseURL != DefaultBaseURL {
		t.Errorf("default baseURL = %q", d.baseURL)
	}
	if _, err := d.Do(context.Background(), Request{Path: "/x"}); !errors.Is(err, ErrDisabled) {
		t.Errorf("disabled Do err = %v, want ErrDisabled", err)
	}
}

func TestDoDisabled(t *testing.T) {
	ctx := context.Background()
	var nilClient *Client
	if _, err := nilClient.Do(ctx, Request{Path: "/x"}); !errors.Is(err, ErrDisabled) {
		t.Fatalf("nil client Do err = %v, want ErrDisabled", err)
	}
	c := NewClient(Config{Account: "a"}) // no secret
	if _, err := c.Do(ctx, Request{Path: "/x"}); !errors.Is(err, ErrDisabled) {
		t.Fatalf("unconfigured Do err = %v, want ErrDisabled", err)
	}
}

func TestDoSignsAndSendsHeaders(t *testing.T) {
	const (
		account = "account-1"
		secret  = "secret-1"
	)
	var gotPath, gotMethod, gotQuery, gotAccount, gotTimestamp, gotAuthorization, gotContentType string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotMethod = r.Method
		gotQuery = r.URL.RawQuery
		gotAccount = r.Header.Get("account")
		gotTimestamp = r.Header.Get("time-stamp")
		gotAuthorization = r.Header.Get("authorization")
		gotContentType = r.Header.Get("Content-Type")
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"optResult":0}`)
	}))
	defer srv.Close()

	c := NewClient(Config{BaseURL: srv.URL, Account: account, Secret: secret})
	resp, err := c.Do(context.Background(), Request{
		Method: http.MethodPost,
		Path:   "/api/aebackend/openmodel/v1/models",
		Query:  url.Values{"page": {"1"}},
		Body:   []byte(`{"hello":"world"}`),
	})
	if err != nil {
		t.Fatalf("Do: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Errorf("status = %d", resp.StatusCode)
	}
	if string(resp.Body) != `{"optResult":0}` {
		t.Errorf("body = %q", resp.Body)
	}
	if gotMethod != http.MethodPost || gotPath != "/api/aebackend/openmodel/v1/models" {
		t.Errorf("request line = %s %s", gotMethod, gotPath)
	}
	if gotQuery != "page=1" {
		t.Errorf("query = %q", gotQuery)
	}
	if gotContentType != "application/json" {
		t.Errorf("content-type = %q", gotContentType)
	}
	if gotAccount != account {
		t.Errorf("account header = %q", gotAccount)
	}
	if _, err := strconv.Atoi(gotTimestamp); err != nil {
		t.Errorf("time-stamp %q is not numeric: %v", gotTimestamp, err)
	}
	if want := SignAuthorization(account, gotTimestamp, secret); gotAuthorization != want {
		t.Errorf("authorization = %q, want recomputed %q", gotAuthorization, want)
	}
}

func TestDoGetWithoutBody(t *testing.T) {
	var gotMethod, gotContentType string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod = r.Method
		gotContentType = r.Header.Get("Content-Type")
		_, _ = io.WriteString(w, `{}`)
	}))
	defer srv.Close()

	c := NewClient(Config{BaseURL: srv.URL, Account: "a", Secret: "s"})
	resp, err := c.Do(context.Background(), Request{Path: "/models"})
	if err != nil {
		t.Fatalf("Do: %v", err)
	}
	if gotMethod != http.MethodGet {
		t.Errorf("method = %q, want GET", gotMethod)
	}
	if gotContentType != "" {
		t.Errorf("content-type = %q, want empty for bodyless GET", gotContentType)
	}
	if resp.StatusCode != http.StatusOK || string(resp.Body) != "{}" {
		t.Errorf("unexpected response: %d %q", resp.StatusCode, resp.Body)
	}
}

func TestDoRejectsBadPath(t *testing.T) {
	c := NewClient(Config{BaseURL: "https://example.com", Account: "a", Secret: "s"})
	if _, err := c.Do(context.Background(), Request{Path: "api/no-slash"}); err == nil {
		t.Fatal("expected error for path without leading slash")
	}
}

func TestDoInvalidBaseURL(t *testing.T) {
	c := NewClient(Config{BaseURL: "not-a-url", Account: "a", Secret: "s"})
	if _, err := c.Do(context.Background(), Request{Path: "/x"}); !errors.Is(err, ErrInvalidBaseURL) {
		t.Fatalf("err = %v, want ErrInvalidBaseURL", err)
	}
}

func TestDoRedirectNotFollowed(t *testing.T) {
	var redirectHit bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/redirect") {
			http.Redirect(w, r, "/target", http.StatusFound)
			return
		}
		redirectHit = true // /target reached — must not happen
		_, _ = io.WriteString(w, "oops")
	}))
	defer srv.Close()

	c := NewClient(Config{BaseURL: srv.URL, Account: "a", Secret: "s"})
	resp, err := c.Do(context.Background(), Request{Path: "/redirect"})
	if err != nil {
		t.Fatalf("Do: %v", err)
	}
	if resp.StatusCode != http.StatusFound {
		t.Errorf("status = %d, want 302 (redirect not followed)", resp.StatusCode)
	}
	if redirectHit {
		t.Error("client followed the redirect")
	}
}

func TestDoResponseBodyLimit(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(bytes.Repeat([]byte("x"), maxResponseBodySize+1))
	}))
	defer srv.Close()

	c := NewClient(Config{BaseURL: srv.URL, Account: "a", Secret: "s"})
	if _, err := c.Do(context.Background(), Request{Path: "/big"}); err == nil || !strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("err = %v, want response-size error", err)
	}
}
