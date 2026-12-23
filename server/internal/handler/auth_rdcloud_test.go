package handler

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/multica-ai/multica/server/internal/auth"
	"github.com/multica-ai/multica/server/internal/middleware"
	"github.com/multica-ai/multica/server/internal/testutil"
	"github.com/multica-ai/multica/server/internal/util/secretbox"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

type rdcloudRoundTripper func(*http.Request) (*http.Response, error)

func (fn rdcloudRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	return fn(req)
}

func rdcloudResponse(req *http.Request, status int, body string) *http.Response {
	return &http.Response{
		StatusCode: status,
		Header:     make(http.Header),
		Body:       io.NopCloser(strings.NewReader(body)),
		Request:    req,
	}
}

const (
	rdcloudTestTokenURL    = "https://srdcloud.example.com/oauth2/token"
	rdcloudTestUserinfoURL = "https://srdcloud.example.com/oauth2/userinfo"
	rdcloudTestCfTokenURL  = "https://srdcloud.example.com/oauth2/cftoken"
)

// setRdcloudTestEnv configures the minimum viable deployment. Tests that
// exercise the "not configured" gate clear individual variables afterwards.
func setRdcloudTestEnv(t *testing.T) {
	t.Helper()
	t.Setenv("RDCLOUD_CLIENT_ID", "test-client")
	t.Setenv("RDCLOUD_CLIENT_SECRET", "test-secret")
	t.Setenv("RDCLOUD_TOKEN_URL", rdcloudTestTokenURL)
	t.Setenv("RDCLOUD_USERINFO_URL", rdcloudTestUserinfoURL)
	// Clear the optional endpoints so an ambient deployment env (e.g. a dev
	// container wired to the real vendor) cannot leak extra requests — the
	// cf-token bridge, redirect default or refresh sweeper — into wire mocks.
	// Tests that exercise them set their own values afterwards.
	t.Setenv("RDCLOUD_CF_TOKEN_URL", "")
	t.Setenv("RDCLOUD_REDIRECT_URI", "")
	t.Setenv("RDCLOUD_REFRESH_URL", "")
}

func TestRdcloudOAuthDefaultClientHasTimeout(t *testing.T) {
	h := newTestHandler(Config{})
	if got := h.rdcloudHTTPClient().Timeout; got <= 0 {
		t.Fatalf("production srdcloud OAuth client timeout = %s, want a bound", got)
	}
}

func TestRdcloudLoginRequiresCode(t *testing.T) {
	setRdcloudTestEnv(t)
	h := newTestHandler(Config{})
	h.rdcloudOAuthHTTPClient = &http.Client{Transport: rdcloudRoundTripper(func(req *http.Request) (*http.Response, error) {
		t.Fatalf("a request without a code must not reach srdcloud: %s", req.URL)
		return nil, nil
	})}
	for _, body := range []string{`{}`, `{"code":""}`, `{`} {
		req := httptest.NewRequest(http.MethodPost, "/auth/rdcloud", strings.NewReader(body))
		testutil.Call(t, h.RdcloudLogin, req).Want(http.StatusBadRequest)
	}
}

// A deployment that has not been wired to unified auth must refuse cleanly
// rather than dial an empty URL, and must not leak which variable is missing.
func TestRdcloudLoginNotConfigured(t *testing.T) {
	for _, missing := range []string{
		"RDCLOUD_CLIENT_ID", "RDCLOUD_CLIENT_SECRET", "RDCLOUD_TOKEN_URL", "RDCLOUD_USERINFO_URL",
	} {
		t.Run(missing, func(t *testing.T) {
			setRdcloudTestEnv(t)
			t.Setenv(missing, "")
			h := newTestHandler(Config{})
			h.rdcloudOAuthHTTPClient = &http.Client{Transport: rdcloudRoundTripper(func(req *http.Request) (*http.Response, error) {
				t.Fatalf("unconfigured login must not reach srdcloud: %s", req.URL)
				return nil, nil
			})}
			req := httptest.NewRequest(http.MethodPost, "/auth/rdcloud", strings.NewReader(`{"code":"test-code"}`))
			var got struct {
				Error string `json:"error"`
				Code  string `json:"code"`
			}
			testutil.Call(t, h.RdcloudLogin, req).Want(http.StatusForbidden).JSON(&got)
			if got.Code != "rdcloud_login_not_configured" || got.Error == "" {
				t.Fatalf("got code=%q error=%q, want the not-configured gate", got.Code, got.Error)
			}
		})
	}
}

func TestRdcloudLoginTokenFailures(t *testing.T) {
	setRdcloudTestEnv(t)
	tests := []struct {
		name       string
		status     int
		body       string
		readErr    error
		requestErr error
		wantStatus int
		wantCode   string
	}{
		{name: "invalid grant", status: 400, body: `{"error":"invalid_grant"}`, wantStatus: 400, wantCode: "oauth_code_invalid"},
		{name: "invalid client", status: 401, body: `{"error":"invalid_client"}`, wantStatus: 502},
		{name: "redirect mismatch", status: 400, body: `{"error":"redirect_uri_mismatch"}`, wantStatus: 502},
		{name: "unauthorized client", status: 400, body: `{"error":"unauthorized_client"}`, wantStatus: 502},
		{name: "unknown provider error", status: 400, body: `{"error":"future_error"}`, wantStatus: 502},
		{name: "rate limited", status: 429, body: `{"error":"rate_limit_exceeded"}`, wantStatus: 502},
		{name: "provider unavailable", status: 503, body: `{"error":"temporarily_unavailable"}`, wantStatus: 502},
		{name: "5xx takes precedence over invalid grant", status: 500, body: `{"error":"invalid_grant"}`, wantStatus: 502},
		{name: "malformed provider error", status: 400, body: `<html>bad gateway</html>`, wantStatus: 502},
		{name: "empty provider error", status: 400, wantStatus: 502},
		{name: "malformed token", status: 200, body: `{`, wantStatus: 502},
		{name: "missing access token", status: 200, body: `{}`, wantStatus: 502},
		{name: "null token", status: 200, body: `null`, wantStatus: 502},
		{name: "empty access token", status: 200, body: `{"access_token":""}`, wantStatus: 502},
		{name: "blank access token", status: 200, body: `{"access_token":"   "}`, wantStatus: 502},
		{name: "wrong access token type", status: 200, body: `{"access_token":42}`, wantStatus: 502},
		{name: "read failure", status: 200, readErr: io.ErrUnexpectedEOF, wantStatus: 502},
		{name: "transport failure", requestErr: errors.New("provider unavailable"), wantStatus: 502},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newTestHandler(Config{})
			h.rdcloudOAuthHTTPClient = &http.Client{Transport: rdcloudRoundTripper(func(req *http.Request) (*http.Response, error) {
				if req.URL.String() != rdcloudTestTokenURL {
					t.Fatalf("token failure must not fetch userinfo: %s", req.URL)
				}
				if tt.requestErr != nil {
					return nil, tt.requestErr
				}
				resp := rdcloudResponse(req, tt.status, tt.body)
				if tt.readErr != nil {
					resp.Body = io.NopCloser(iotest.ErrReader(tt.readErr))
				}
				return resp, nil
			})}
			req := httptest.NewRequest(http.MethodPost, "/auth/rdcloud", strings.NewReader(`{"code":"test-code"}`))
			var got struct {
				Error string `json:"error"`
				Code  string `json:"code"`
			}
			testutil.Call(t, h.RdcloudLogin, req).Want(tt.wantStatus).JSON(&got)
			if got.Code != tt.wantCode || got.Error == "" {
				t.Fatalf("got code=%q error=%q, want code=%q and a fallback message", got.Code, got.Error, tt.wantCode)
			}
		})
	}
}

func TestRdcloudLoginUserInfoFailures(t *testing.T) {
	setRdcloudTestEnv(t)
	tests := []struct {
		name       string
		status     int
		body       string
		readErr    error
		requestErr error
		wantStatus int
		wantCode   string
	}{
		{name: "unauthorized", status: 401, body: `{"error":"unauthenticated"}`, wantStatus: 502},
		{name: "forbidden", status: 403, body: `{"error":"forbidden"}`, wantStatus: 502},
		{name: "rate limited", status: 429, body: `{"error":"rate_limited"}`, wantStatus: 502},
		{name: "provider unavailable", status: 503, body: `{"error":"unavailable"}`, wantStatus: 502},
		{name: "error status with profile fields", status: 500, body: `{"email":"user@example.com"}`, wantStatus: 502},
		{name: "non-JSON provider failure", status: 502, body: `<html>bad gateway</html>`, wantStatus: 502},
		{name: "missing email on a successful response", status: 200, body: `{"name":"No Email"}`, wantStatus: 400, wantCode: "rdcloud_account_no_email"},
		{name: "blank email on a successful response", status: 200, body: `{"email":"   "}`, wantStatus: 400, wantCode: "rdcloud_account_no_email"},
		{name: "subject without email", status: 200, body: `{"sub":"u-1"}`, wantStatus: 400, wantCode: "rdcloud_account_no_email"},
		{name: "null profile", status: 200, body: `null`, wantStatus: 502},
		{name: "malformed profile", status: 200, body: `{`, wantStatus: 502},
		{name: "wrong email type", status: 200, body: `{"email":42}`, wantStatus: 502},
		{name: "empty profile response", status: 200, wantStatus: 502},
		{name: "read failure", status: 200, readErr: io.ErrUnexpectedEOF, wantStatus: 502},
		{name: "unreadable provider failure", status: 503, readErr: io.ErrUnexpectedEOF, wantStatus: 502},
		{name: "transport failure", requestErr: errors.New("provider unavailable"), wantStatus: 502},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newTestHandler(Config{})
			h.rdcloudOAuthHTTPClient = &http.Client{Transport: rdcloudRoundTripper(func(req *http.Request) (*http.Response, error) {
				switch req.URL.String() {
				case rdcloudTestTokenURL:
					return rdcloudResponse(req, http.StatusOK, `{"access_token":"test-token"}`), nil
				case rdcloudTestUserinfoURL:
					if tt.requestErr != nil {
						return nil, tt.requestErr
					}
					resp := rdcloudResponse(req, tt.status, tt.body)
					if tt.readErr != nil {
						resp.Body = io.NopCloser(iotest.ErrReader(tt.readErr))
					}
					return resp, nil
				default:
					t.Fatalf("unexpected srdcloud OAuth request: %s", req.URL)
					return nil, nil
				}
			})}
			req := httptest.NewRequest(http.MethodPost, "/auth/rdcloud", strings.NewReader(`{"code":"test-code"}`))
			var got struct {
				Error string `json:"error"`
				Code  string `json:"code"`
			}
			testutil.Call(t, h.RdcloudLogin, req).Want(tt.wantStatus).JSON(&got)
			if got.Code != tt.wantCode || got.Error == "" {
				t.Fatalf("got code=%q error=%q, want code=%q and a fallback message", got.Code, got.Error, tt.wantCode)
			}
		})
	}
}

// The token exchange must carry the authorization-code grant and the client
// credentials, and the userinfo call must present the exchanged token.
func TestRdcloudLoginWireContract(t *testing.T) {
	setRdcloudTestEnv(t)
	t.Setenv("RDCLOUD_REDIRECT_URI", "http://localhost/auth/rdcloud/callback")
	h := newTestHandler(Config{})
	requests := 0
	h.rdcloudOAuthHTTPClient = &http.Client{Transport: rdcloudRoundTripper(func(req *http.Request) (*http.Response, error) {
		requests++
		switch req.URL.String() {
		case rdcloudTestTokenURL:
			if req.Method != http.MethodPost {
				t.Fatalf("token exchange method = %s, want POST", req.Method)
			}
			if got := req.Header.Get("Content-Type"); got != "application/x-www-form-urlencoded" {
				t.Errorf("token request Content-Type = %q", got)
			}
			if err := req.ParseForm(); err != nil {
				t.Fatal(err)
			}
			want := map[string]string{
				"code":          "test-code",
				"client_id":     "test-client",
				"client_secret": "test-secret",
				"grant_type":    "authorization_code",
				"redirect_uri":  "http://localhost/auth/rdcloud/callback",
			}
			for k, v := range want {
				if got := req.PostForm.Get(k); got != v {
					t.Errorf("token form %s = %q, want %q", k, got, v)
				}
			}
			return rdcloudResponse(req, http.StatusOK, `{"access_token":"test-token","refresh_token":"test-refresh","expires_in":1800}`), nil
		case rdcloudTestUserinfoURL:
			if req.Header.Get("Authorization") != "Bearer test-token" {
				t.Fatal("userinfo request did not use the exchanged token")
			}
			// No email: the flow stops before any user is created, which keeps
			// this test independent of the database.
			return rdcloudResponse(req, http.StatusOK, `{"sub":"u-1","name":"No Email"}`), nil
		default:
			t.Fatalf("unexpected srdcloud OAuth request: %s", req.URL)
			return nil, nil
		}
	})}
	req := httptest.NewRequest(http.MethodPost, "/auth/rdcloud", strings.NewReader(`{"code":"test-code"}`))
	testutil.Call(t, h.RdcloudLogin, req).Want(http.StatusBadRequest)
	if requests != 2 {
		t.Fatalf("requests = %d, want exactly one token exchange and one userinfo fetch", requests)
	}
}

// An explicit redirect_uri from the browser wins over the server default, so
// the web app and the CLI can use different callbacks with one deployment.
func TestRdcloudLoginRedirectURIPreference(t *testing.T) {
	setRdcloudTestEnv(t)
	t.Setenv("RDCLOUD_REDIRECT_URI", "http://localhost/auth/rdcloud/callback")
	h := newTestHandler(Config{})
	h.rdcloudOAuthHTTPClient = &http.Client{Transport: rdcloudRoundTripper(func(req *http.Request) (*http.Response, error) {
		if err := req.ParseForm(); err != nil {
			t.Fatal(err)
		}
		if got := req.PostForm.Get("redirect_uri"); got != "http://127.0.0.1:9999/cli" {
			t.Fatalf("redirect_uri = %q, want the caller-supplied value", got)
		}
		return rdcloudResponse(req, http.StatusBadRequest, `{"error":"invalid_grant"}`), nil
	})}
	req := httptest.NewRequest(http.MethodPost, "/auth/rdcloud",
		bytes.NewBufferString(`{"code":"test-code","redirect_uri":"http://127.0.0.1:9999/cli"}`))
	testutil.Call(t, h.RdcloudLogin, req).Want(http.StatusBadRequest)
}

// The PKCE verifier bound to the authorize leg must reach the token exchange
// verbatim; without one the form must not carry an empty code_verifier.
func TestRdcloudLoginForwardsCodeVerifier(t *testing.T) {
	setRdcloudTestEnv(t)
	for _, tt := range []struct {
		name         string
		requestBody  string
		wantVerifier string
	}{
		{"present", `{"code":"test-code","code_verifier":"verifier-43-chars"}`, "verifier-43-chars"},
		{"absent", `{"code":"test-code"}`, ""},
		{"blank", `{"code":"test-code","code_verifier":"   "}`, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			h := newTestHandler(Config{})
			h.rdcloudOAuthHTTPClient = &http.Client{Transport: rdcloudRoundTripper(func(req *http.Request) (*http.Response, error) {
				if req.URL.String() == rdcloudTestUserinfoURL {
					// No email: stops before any user is created (DB-independent).
					return rdcloudResponse(req, http.StatusOK, `{"sub":"u-1"}`), nil
				}
				if err := req.ParseForm(); err != nil {
					t.Fatal(err)
				}
				if got := req.PostForm.Get("code_verifier"); got != tt.wantVerifier {
					t.Fatalf("code_verifier = %q, want %q", got, tt.wantVerifier)
				}
				if tt.wantVerifier == "" {
					if _, ok := req.PostForm["code_verifier"]; ok {
						t.Fatal("an absent verifier must not add an empty form key")
					}
				}
				return rdcloudResponse(req, http.StatusOK, `{"access_token":"test-token"}`), nil
			})}
			req := httptest.NewRequest(http.MethodPost, "/auth/rdcloud", strings.NewReader(tt.requestBody))
			testutil.Call(t, h.RdcloudLogin, req).Want(http.StatusBadRequest)
		})
	}
}

// GitHub-style gateways can report errors form-encoded; the actionable
// invalid-grant diagnosis must survive that shape too.
func TestRdcloudLoginFormEncodedInvalidGrant(t *testing.T) {
	setRdcloudTestEnv(t)
	h := newTestHandler(Config{})
	h.rdcloudOAuthHTTPClient = &http.Client{Transport: rdcloudRoundTripper(func(req *http.Request) (*http.Response, error) {
		return rdcloudResponse(req, http.StatusBadRequest, `error=invalid_grant&error_description=code+expired`), nil
	})}
	req := httptest.NewRequest(http.MethodPost, "/auth/rdcloud", strings.NewReader(`{"code":"test-code"}`))
	var got struct {
		Error string `json:"error"`
		Code  string `json:"code"`
	}
	testutil.Call(t, h.RdcloudLogin, req).Want(http.StatusBadRequest).JSON(&got)
	if got.Code != "oauth_code_invalid" {
		t.Fatalf("code = %q, want oauth_code_invalid", got.Code)
	}
}

func TestRdcloudLoginActionableErrorCodes(t *testing.T) {
	setRdcloudTestEnv(t)
	tests := []struct {
		name       string
		cfg        Config
		userBody   string
		wantStatus int
		wantCode   string
		wantError  string
	}{
		{
			name:       "signup prohibited",
			cfg:        Config{AllowSignup: false},
			userBody:   `{"email":"new@example.com"}`,
			wantStatus: http.StatusForbidden,
			wantCode:   "signup_prohibited",
			wantError:  "user registration is disabled on this self-hosted instance",
		},
		{
			name:       "email not allowed",
			cfg:        Config{AllowSignup: true, AllowedEmailDomains: []string{"company.com"}},
			userBody:   `{"email":"new@example.com"}`,
			wantStatus: http.StatusForbidden,
			wantCode:   "email_not_allowed",
			wantError:  "email address or domain not allowed on this instance",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newTestHandler(tt.cfg)
			h.Queries = db.New(&mockDB{getUserErr: pgx.ErrNoRows})
			h.rdcloudOAuthHTTPClient = &http.Client{Transport: rdcloudRoundTripper(func(req *http.Request) (*http.Response, error) {
				switch req.URL.String() {
				case rdcloudTestTokenURL:
					return rdcloudResponse(req, http.StatusOK, `{"access_token":"test-token"}`), nil
				case rdcloudTestUserinfoURL:
					return rdcloudResponse(req, http.StatusOK, tt.userBody), nil
				default:
					t.Fatalf("unexpected srdcloud OAuth request: %s", req.URL)
					return nil, nil
				}
			})}
			req := httptest.NewRequest(http.MethodPost, "/auth/rdcloud",
				bytes.NewBufferString(`{"code":"test-code","redirect_uri":"http://localhost/auth/rdcloud/callback"}`))
			var got struct {
				Error string `json:"error"`
				Code  string `json:"code"`
			}
			testutil.Call(t, h.RdcloudLogin, req).Want(tt.wantStatus).JSON(&got)
			if got.Code != tt.wantCode || got.Error != tt.wantError {
				t.Fatalf("got code=%q error=%q, want code=%q error=%q", got.Code, got.Error, tt.wantCode, tt.wantError)
			}
		})
	}
}

func TestRdcloudLoginActionableErrorMapping(t *testing.T) {
	tests := []struct {
		name      string
		err       error
		wantCode  string
		wantError string
	}{
		{"account disabled", auth.ErrTemporarilyDisabledUser, "account_disabled", auth.TemporarilyDisabledUserError},
		{"signup prohibited", ErrSignupProhibited, "signup_prohibited", ErrSignupProhibited.Error()},
		{"email not allowed", ErrEmailNotAllowed, "email_not_allowed", ErrEmailNotAllowed.Error()},
		{"wrapped signup restriction", fmt.Errorf("signup: %w", ErrEmailNotAllowed), "email_not_allowed", ErrEmailNotAllowed.Error()},
		{"future signup restriction", SignupError{Message: "another signup restriction"}, "", "another signup restriction"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var got struct {
				Error string `json:"error"`
				Code  string `json:"code"`
			}
			req := httptest.NewRequest(http.MethodGet, "/auth/rdcloud", nil)
			testutil.Call(t, func(w http.ResponseWriter, _ *http.Request) {
				if !writeRdcloudLoginActionableError(w, tt.err) {
					t.Fatalf("actionable error was not handled: %v", tt.err)
				}
			}, req).Want(http.StatusForbidden).JSON(&got)
			if got.Code != tt.wantCode || got.Error != tt.wantError {
				t.Fatalf("got code=%q error=%q, want code=%q error=%q", got.Code, got.Error, tt.wantCode, tt.wantError)
			}
		})
	}
}

// P1 (the unified-auth wire format) is still open, so the parsers must accept
// both the bare OAuth/OIDC shape and the enterprise envelope variants.
func TestParseRdcloudTokenResponse(t *testing.T) {
	tests := []struct {
		name        string
		body        string
		wantAccess  string
		wantRefresh string
		wantExpires int64
		wantErr     bool
	}{
		{name: "bare", body: `{"access_token":"a","refresh_token":"r","expires_in":1800}`, wantAccess: "a", wantRefresh: "r", wantExpires: 1800},
		{name: "data envelope", body: `{"code":0,"data":{"access_token":"a","expires_in":60}}`, wantAccess: "a", wantExpires: 60},
		{name: "result envelope", body: `{"result":{"access_token":"a"}}`, wantAccess: "a"},
		{name: "no token", body: `{}`, wantAccess: ""},
		{name: "null", body: `null`, wantErr: true},
		{name: "malformed", body: `{`, wantErr: true},
		// Vendor spellings observed in the CodeFreeSpace desktop client.
		{name: "xcf only", body: `{"x_cf_token":"xa","x_cf_refresh_token":"xr","x_cf_token_expires_in":900}`, wantAccess: "xa", wantRefresh: "xr", wantExpires: 900},
		{name: "xcf wins over standard", body: `{"access_token":"a","x_cf_token":"xa","expires_in":60,"x_cf_token_expires_in":900}`, wantAccess: "xa", wantExpires: 900},
		{name: "xcf refresh fallback", body: `{"access_token":"a","x_cf_refresh_token":"xr"}`, wantAccess: "a", wantRefresh: "xr"},
		{name: "xcf envelope", body: `{"code":0,"data":{"x_cf_token":"xa","x_cf_token_expires_in":30}}`, wantAccess: "xa", wantExpires: 30},
		{name: "form encoded", body: `access_token=a&refresh_token=r&token_type=bearer&expires_in=1800`, wantAccess: "a", wantRefresh: "r", wantExpires: 1800},
		{name: "form xcf", body: `x_cf_token=xa&x_cf_refresh_token=xr&x_cf_token_expires_in=60`, wantAccess: "xa", wantRefresh: "xr", wantExpires: 60},
		{name: "form url encoded values", body: `access_token=a%2Bb%2Fc&expires_in=45`, wantAccess: "a+b/c", wantExpires: 45},
		{name: "json string wrapper", body: `"access_token=a&expires_in=30"`, wantAccess: "a", wantExpires: 30},
		{name: "json string wrapper object", body: `"{\"access_token\":\"a\"}"`, wantAccess: "a"},
		// The real /user cf-token bridge returns string-encoded seconds.
		{name: "string expires", body: `{"access_token":"a","expires_in":"1800"}`, wantAccess: "a", wantExpires: 1800},
		{name: "string xcf expires", body: `{"x_cf_token":"xa","x_cf_refresh_token":"xr","x_cf_token_expires_in":"900"}`, wantAccess: "xa", wantRefresh: "xr", wantExpires: 900},
		{name: "empty string expires", body: `{"access_token":"a","expires_in":""}`, wantAccess: "a"},
		{name: "null expires", body: `{"access_token":"a","expires_in":null}`, wantAccess: "a"},
		{name: "form without token", body: `foo=bar`, wantAccess: ""},
		{name: "form bad escape", body: `access_token=%zz`, wantErr: true},
		{name: "empty body", body: ``, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parseRdcloudTokenResponse([]byte(tt.body))
			if tt.wantErr {
				if err == nil {
					t.Fatal("expected a parse error")
				}
				return
			}
			if err != nil {
				t.Fatalf("parse: %v", err)
			}
			if got.AccessToken != tt.wantAccess || got.RefreshToken != tt.wantRefresh || int64(got.ExpiresIn) != tt.wantExpires {
				t.Fatalf("got %+v, want access=%q refresh=%q expires=%d", got, tt.wantAccess, tt.wantRefresh, tt.wantExpires)
			}
		})
	}
}

func TestParseRdcloudUserInfo(t *testing.T) {
	tests := []struct {
		name      string
		body      string
		wantSub   string
		wantEmail string
		wantName  string
		wantPic   string
		wantErr   bool
	}{
		{
			name: "oidc", body: `{"sub":"s1","email":"a@example.com","name":"A","picture":"p"}`,
			wantSub: "s1", wantEmail: "a@example.com", wantName: "A", wantPic: "p",
		},
		{
			name: "enterprise camelCase", body: `{"userId":"u1","mail":"b@example.com","displayName":"B","avatarUrl":"q"}`,
			wantSub: "u1", wantEmail: "b@example.com", wantName: "B", wantPic: "q",
		},
		{
			name: "snake and nickName", body: `{"user_id":"u2","email":"c@example.com","nickName":"C","avatar":"r"}`,
			wantSub: "u2", wantEmail: "c@example.com", wantName: "C", wantPic: "r",
		},
		{
			name: "data envelope", body: `{"code":0,"data":{"id":"u3","email":"d@example.com","userName":"D"}}`,
			wantSub: "u3", wantEmail: "d@example.com", wantName: "D",
		},
		{
			name: "user envelope", body: `{"user":{"sub":"u4","email":"e@example.com"}}`,
			wantSub: "u4", wantEmail: "e@example.com",
		},
		{name: "userAccount email", body: `{"name":"U","userAccount":"u@example.com"}`, wantEmail: "u@example.com", wantName: "U"},
		{name: "userEmail field", body: `{"userEmail":"v@example.com"}`, wantEmail: "v@example.com"},
		{name: "userAccount not an email", body: `{"userAccount":"loginname"}`, wantName: "loginname"},
		{name: "empty", body: `{}`},
		{name: "null", body: `null`, wantErr: true},
		{name: "malformed", body: `{`, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parseRdcloudUserInfo([]byte(tt.body))
			if tt.wantErr {
				if err == nil {
					t.Fatal("expected a parse error")
				}
				return
			}
			if err != nil {
				t.Fatalf("parse: %v", err)
			}
			if got.subject() != tt.wantSub || got.emailAddr() != tt.wantEmail ||
				got.displayName() != tt.wantName || got.avatarURL() != tt.wantPic {
				t.Fatalf("got sub=%q email=%q name=%q pic=%q, want %q/%q/%q/%q",
					got.subject(), got.emailAddr(), got.displayName(), got.avatarURL(),
					tt.wantSub, tt.wantEmail, tt.wantName, tt.wantPic)
			}
		})
	}
}

func TestRdcloudLoginSuccessfulExistingUser(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	setRdcloudTestEnv(t)
	email := "rdcloud-login-success@example.com"
	userID := dbfx.User(t, "Rdcloud OAuth User", email)
	// Existing users can still sign in when new registrations are restricted.
	h := newTestHandler(Config{AllowSignup: false, AllowedEmailDomains: []string{"company.com"}})
	h.Queries = testHandler.Queries
	requests := 0
	h.rdcloudOAuthHTTPClient = &http.Client{Transport: rdcloudRoundTripper(func(req *http.Request) (*http.Response, error) {
		requests++
		switch req.URL.String() {
		case rdcloudTestTokenURL:
			if err := req.ParseForm(); err != nil {
				t.Fatal(err)
			}
			if req.Form.Get("code") != "test-code" || req.Form.Get("redirect_uri") != "http://localhost/auth/rdcloud/callback" {
				t.Fatalf("unexpected token exchange form: %v", req.Form)
			}
			return rdcloudResponse(req, http.StatusOK, `{"access_token":"test-token"}`), nil
		case rdcloudTestUserinfoURL:
			if req.Header.Get("Authorization") != "Bearer test-token" {
				t.Fatal("userinfo request did not use the exchanged token")
			}
			return rdcloudResponse(req, http.StatusOK, `{"email":" RDCLOUD-LOGIN-SUCCESS@EXAMPLE.COM "}`), nil
		default:
			t.Fatalf("unexpected srdcloud OAuth request: %s", req.URL)
			return nil, nil
		}
	})}
	req := httptest.NewRequest(http.MethodPost, "/auth/rdcloud",
		strings.NewReader(`{"code":"test-code","redirect_uri":"http://localhost/auth/rdcloud/callback"}`))
	var got LoginResponse
	resp := testutil.Call(t, h.RdcloudLogin, req).Want(http.StatusOK).JSON(&got)
	if requests != 2 || got.Token == "" || got.User.ID != userID || got.User.Email != email {
		t.Fatalf("unexpected successful login: requests=%d, token present=%t, user=%+v", requests, got.Token != "", got.User)
	}
	var authCookie, csrfCookie *http.Cookie
	for _, cookie := range resp.Result().Cookies() {
		switch cookie.Name {
		case auth.AuthCookieName:
			authCookie = cookie
		case auth.CSRFCookieName:
			csrfCookie = cookie
		}
	}
	if authCookie == nil || authCookie.Value != got.Token || csrfCookie == nil || csrfCookie.Value == "" {
		t.Fatal("successful srdcloud login must return matching auth and CSRF cookies")
	}

	// Exercise the issued JWT through the same middleware that accepts browser sessions.
	meReq := httptest.NewRequest(http.MethodGet, "/users/me", nil)
	meReq.AddCookie(authCookie)
	protected := middleware.Auth(h.Queries, nil, nil)(http.HandlerFunc(h.GetMe))
	var me UserResponse
	testutil.Call(t, protected.ServeHTTP, meReq).Want(http.StatusOK).JSON(&me)
	if me.ID != userID || me.Email != email {
		t.Fatalf("srdcloud session resolved to the wrong user: %+v", me)
	}

	csrfReq := httptest.NewRequest(http.MethodPost, "/users/me", nil)
	csrfReq.AddCookie(authCookie)
	csrfReq.Header.Set("X-CSRF-Token", csrfCookie.Value)
	if !auth.ValidateCSRF(csrfReq) {
		t.Fatal("srdcloud login cookies must allow authenticated browser writes")
	}
}

// rdcloudIdentityTable reports whether migration 781 has been applied to the
// test database, so the persistence tests skip on an older schema instead of
// failing for an unrelated reason.
func rdcloudIdentityTable(t *testing.T) bool {
	t.Helper()
	var exists bool
	if err := testPool.QueryRow(context.Background(),
		`SELECT to_regclass('public.rdcloud_identity') IS NOT NULL`).Scan(&exists); err != nil {
		t.Fatalf("probe rdcloud_identity: %v", err)
	}
	return exists
}

func TestRdcloudIdentityPersistsSealedTokens(t *testing.T) {
	if testHandler == nil || testPool == nil {
		t.Skip("database not available")
	}
	if !rdcloudIdentityTable(t) {
		t.Skip("migration 781 not applied")
	}
	setRdcloudTestEnv(t)
	email := "rdcloud-identity-sealed@example.com"
	userID := dbfx.User(t, "Rdcloud Identity User", email)
	t.Cleanup(func() {
		_, _ = testPool.Exec(context.Background(), `DELETE FROM rdcloud_identity WHERE user_id = $1`, userID)
	})

	key := bytes.Repeat([]byte{7}, 32)
	box, err := secretbox.New(key)
	if err != nil {
		t.Fatalf("secretbox: %v", err)
	}
	h := newTestHandler(Config{AllowSignup: true})
	h.Queries = testHandler.Queries
	h.DB = testPool
	h.RdcloudSecretBox = box
	h.rdcloudOAuthHTTPClient = &http.Client{Transport: rdcloudRoundTripper(func(req *http.Request) (*http.Response, error) {
		switch req.URL.String() {
		case rdcloudTestTokenURL:
			return rdcloudResponse(req, http.StatusOK,
				`{"access_token":"plain-access","refresh_token":"plain-refresh","expires_in":1800}`), nil
		case rdcloudTestUserinfoURL:
			return rdcloudResponse(req, http.StatusOK, `{"sub":"srd-1","email":"`+email+`"}`), nil
		default:
			t.Fatalf("unexpected srdcloud OAuth request: %s", req.URL)
			return nil, nil
		}
	})}
	req := httptest.NewRequest(http.MethodPost, "/auth/rdcloud", strings.NewReader(`{"code":"test-code"}`))
	testutil.Call(t, h.RdcloudLogin, req).Want(http.StatusOK)

	var subject, storedEmail string
	var accessEnc, refreshEnc []byte
	if err := testPool.QueryRow(context.Background(), `
		SELECT rdcloud_user_id, email, access_token_enc, refresh_token_enc
		FROM rdcloud_identity WHERE user_id = $1`, userID).
		Scan(&subject, &storedEmail, &accessEnc, &refreshEnc); err != nil {
		t.Fatalf("read rdcloud_identity: %v", err)
	}
	if subject != "srd-1" || storedEmail != email {
		t.Fatalf("identity binding = %q/%q, want srd-1/%s", subject, storedEmail, email)
	}
	for _, tc := range []struct {
		name string
		enc  []byte
		want string
	}{{"access", accessEnc, "plain-access"}, {"refresh", refreshEnc, "plain-refresh"}} {
		if bytes.Contains(tc.enc, []byte(tc.want)) {
			t.Fatalf("%s token was stored in plaintext", tc.name)
		}
		opened, err := box.Open(tc.enc)
		if err != nil || string(opened) != tc.want {
			t.Fatalf("%s token did not round-trip through the secretbox: %v", tc.name, err)
		}
	}

	// A second sign-in upserts the same row rather than creating a duplicate.
	req2 := httptest.NewRequest(http.MethodPost, "/auth/rdcloud", strings.NewReader(`{"code":"test-code"}`))
	testutil.Call(t, h.RdcloudLogin, req2).Want(http.StatusOK)
	var rows int
	if err := testPool.QueryRow(context.Background(),
		`SELECT count(*) FROM rdcloud_identity WHERE user_id = $1`, userID).Scan(&rows); err != nil {
		t.Fatalf("count rdcloud_identity: %v", err)
	}
	if rows != 1 {
		t.Fatalf("rdcloud_identity rows = %d, want 1 (upsert by user_id)", rows)
	}
}

// Without an at-rest key the binding is still recorded, but the token columns
// stay NULL: plaintext provider tokens must never reach the database.
func TestRdcloudIdentityWithoutSecretBoxStoresNoTokens(t *testing.T) {
	if testHandler == nil || testPool == nil {
		t.Skip("database not available")
	}
	if !rdcloudIdentityTable(t) {
		t.Skip("migration 781 not applied")
	}
	setRdcloudTestEnv(t)
	email := "rdcloud-identity-nokey@example.com"
	userID := dbfx.User(t, "Rdcloud No Key User", email)
	t.Cleanup(func() {
		_, _ = testPool.Exec(context.Background(), `DELETE FROM rdcloud_identity WHERE user_id = $1`, userID)
	})

	h := newTestHandler(Config{AllowSignup: true})
	h.Queries = testHandler.Queries
	h.DB = testPool
	h.RdcloudSecretBox = nil
	h.rdcloudOAuthHTTPClient = &http.Client{Transport: rdcloudRoundTripper(func(req *http.Request) (*http.Response, error) {
		switch req.URL.String() {
		case rdcloudTestTokenURL:
			return rdcloudResponse(req, http.StatusOK, `{"access_token":"plain-access","refresh_token":"plain-refresh"}`), nil
		case rdcloudTestUserinfoURL:
			return rdcloudResponse(req, http.StatusOK, `{"sub":"srd-2","email":"`+email+`"}`), nil
		default:
			t.Fatalf("unexpected srdcloud OAuth request: %s", req.URL)
			return nil, nil
		}
	})}
	req := httptest.NewRequest(http.MethodPost, "/auth/rdcloud", strings.NewReader(`{"code":"test-code"}`))
	testutil.Call(t, h.RdcloudLogin, req).Want(http.StatusOK)

	var accessEnc, refreshEnc []byte
	if err := testPool.QueryRow(context.Background(),
		`SELECT access_token_enc, refresh_token_enc FROM rdcloud_identity WHERE user_id = $1`, userID).
		Scan(&accessEnc, &refreshEnc); err != nil {
		t.Fatalf("read rdcloud_identity: %v", err)
	}
	if accessEnc != nil || refreshEnc != nil {
		t.Fatal("provider tokens must not be persisted without an at-rest key")
	}
}

// The full vendor shape observed in the CodeFreeSpace desktop client: a
// form-encoded x_cf_* token response and a profile carrying userAccount.
// The exchanged x_cf token must be the Bearer credential and must round-trip
// through the at-rest seal.
func TestRdcloudLoginVendorTokenShape(t *testing.T) {
	if testHandler == nil || testPool == nil {
		t.Skip("database not available")
	}
	if !rdcloudIdentityTable(t) {
		t.Skip("migration 781 not applied")
	}
	setRdcloudTestEnv(t)
	email := "rdcloud-vendor-shape@example.com"
	// Default email-prefix name: the handler backfills the profile's
	// userAccount as the display name for such users.
	userID := dbfx.User(t, "rdcloud-vendor-shape", email)
	t.Cleanup(func() {
		_, _ = testPool.Exec(context.Background(), `DELETE FROM rdcloud_identity WHERE user_id = $1`, userID)
	})

	key := bytes.Repeat([]byte{9}, 32)
	box, err := secretbox.New(key)
	if err != nil {
		t.Fatalf("secretbox: %v", err)
	}
	h := newTestHandler(Config{AllowSignup: true})
	h.Queries = testHandler.Queries
	h.DB = testPool
	h.RdcloudSecretBox = box
	h.rdcloudOAuthHTTPClient = &http.Client{Transport: rdcloudRoundTripper(func(req *http.Request) (*http.Response, error) {
		switch req.URL.String() {
		case rdcloudTestTokenURL:
			return rdcloudResponse(req, http.StatusOK,
				`x_cf_token=vendor-access&x_cf_refresh_token=vendor-refresh&x_cf_token_expires_in=1800`), nil
		case rdcloudTestUserinfoURL:
			if req.Header.Get("Authorization") != "Bearer vendor-access" {
				t.Fatal("userinfo request did not use the x_cf token as Bearer")
			}
			return rdcloudResponse(req, http.StatusOK,
				`{"userId":"srd-vendor-1","userAccount":"Vendor Account","email":"`+email+`"}`), nil
		default:
			t.Fatalf("unexpected srdcloud OAuth request: %s", req.URL)
			return nil, nil
		}
	})}
	req := httptest.NewRequest(http.MethodPost, "/auth/rdcloud",
		strings.NewReader(`{"code":"test-code","code_verifier":"verifier-43-chars"}`))
	var got LoginResponse
	testutil.Call(t, h.RdcloudLogin, req).Want(http.StatusOK).JSON(&got)
	if got.User.ID != userID || got.User.Name != "Vendor Account" {
		t.Fatalf("vendor-shape login resolved the wrong user/name: %+v", got.User)
	}

	var accessEnc, refreshEnc []byte
	var expiresAt *time.Time
	if err := testPool.QueryRow(context.Background(), `
		SELECT access_token_enc, refresh_token_enc, token_expires_at
		FROM rdcloud_identity WHERE user_id = $1`, userID).
		Scan(&accessEnc, &refreshEnc, &expiresAt); err != nil {
		t.Fatalf("read rdcloud_identity: %v", err)
	}
	for _, tc := range []struct {
		name string
		enc  []byte
		want string
	}{{"access", accessEnc, "vendor-access"}, {"refresh", refreshEnc, "vendor-refresh"}} {
		opened, err := box.Open(tc.enc)
		if err != nil || string(opened) != tc.want {
			t.Fatalf("%s token did not round-trip through the secretbox: %v", tc.name, err)
		}
	}
	if expiresAt == nil || time.Until(*expiresAt) <= 0 {
		t.Fatal("x_cf_token_expires_in must populate token_expires_at")
	}
}

// rdcloudIdentityFailDB passes every statement through to the real pool
// EXCEPT the rdcloud_identity upsert, which it fails.
type rdcloudIdentityFailDB struct{ inner db.DBTX }

var errInjectedRdcloudIdentityWrite = errors.New("injected rdcloud identity write failure")

func (f rdcloudIdentityFailDB) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	if strings.Contains(sql, "INTO rdcloud_identity") {
		return pgconn.CommandTag{}, errInjectedRdcloudIdentityWrite
	}
	return f.inner.Exec(ctx, sql, args...)
}

func (f rdcloudIdentityFailDB) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	return f.inner.Query(ctx, sql, args...)
}

func (f rdcloudIdentityFailDB) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	return f.inner.QueryRow(ctx, sql, args...)
}

// A persistence failure is best effort: the user already authenticated, so the
// session must still be issued.
func TestRdcloudLoginSurvivesIdentityPersistenceFailure(t *testing.T) {
	if testHandler == nil || testPool == nil {
		t.Skip("database not available")
	}
	setRdcloudTestEnv(t)
	email := "rdcloud-persist-failure@example.com"
	userID := dbfx.User(t, "Rdcloud Persist Failure", email)
	h := newTestHandler(Config{AllowSignup: true})
	h.Queries = testHandler.Queries
	h.DB = rdcloudIdentityFailDB{inner: testPool}
	h.rdcloudOAuthHTTPClient = &http.Client{Transport: rdcloudRoundTripper(func(req *http.Request) (*http.Response, error) {
		switch req.URL.String() {
		case rdcloudTestTokenURL:
			return rdcloudResponse(req, http.StatusOK, `{"access_token":"test-token"}`), nil
		case rdcloudTestUserinfoURL:
			return rdcloudResponse(req, http.StatusOK, `{"sub":"srd-3","email":"`+email+`"}`), nil
		default:
			t.Fatalf("unexpected srdcloud OAuth request: %s", req.URL)
			return nil, nil
		}
	})}
	req := httptest.NewRequest(http.MethodPost, "/auth/rdcloud", strings.NewReader(`{"code":"test-code"}`))
	var got LoginResponse
	testutil.Call(t, h.RdcloudLogin, req).Want(http.StatusOK).JSON(&got)
	if got.Token == "" || got.User.ID != userID {
		t.Fatalf("identity persistence failure must not block the session: %+v", got.User)
	}
}

// The vendor's unified-auth token response carries uid + ori_session_id; both
// must survive parsing in form and JSON shapes (and the camelCase fallbacks).
func TestParseRdcloudTokenResponseVendorIdentity(t *testing.T) {
	for _, tt := range []struct {
		name        string
		body        string
		wantUID     string
		wantSession string
	}{
		{"form", `access_token=a&uid=365202&ori_session_id=sess-1`, "365202", "sess-1"},
		{"json", `{"access_token":"a","uid":"365202","ori_session_id":"sess-1"}`, "365202", "sess-1"},
		{"json alt spellings", `{"access_token":"a","userId":"u9","sessionId":"s9"}`, "u9", "s9"},
		{"form without identity", `access_token=a`, "", ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parseRdcloudTokenResponse([]byte(tt.body))
			if err != nil {
				t.Fatalf("parse: %v", err)
			}
			if got.UID != tt.wantUID || got.SessionID != tt.wantSession {
				t.Fatalf("uid=%q session=%q, want %q/%q", got.UID, got.SessionID, tt.wantUID, tt.wantSession)
			}
		})
	}
}

// When the token response carries uid, the profile fetch must mirror the
// desktop client's LEGACY auth: GET {userinfo}/{uid} with userId/sessionId/
// projectId headers and NO Bearer credential and NO business signature.
// DB-independent: the profile has no email, so the flow stops before any user
// is created, but both provider requests still happen.
func TestRdcloudLoginVendorLegacyProfileWire(t *testing.T) {
	setRdcloudTestEnv(t)
	h := newTestHandler(Config{})
	requests := 0
	h.rdcloudOAuthHTTPClient = &http.Client{Transport: rdcloudRoundTripper(func(req *http.Request) (*http.Response, error) {
		requests++
		switch req.URL.String() {
		case rdcloudTestTokenURL:
			return rdcloudResponse(req, http.StatusOK,
				`access_token=oauth-at&uid=365202&ori_session_id=sess-1`), nil
		case rdcloudTestUserinfoURL + "/365202":
			if req.Header.Get("Authorization") != "" {
				t.Fatal("vendor legacy profile must NOT send a Bearer credential")
			}
			if got := req.Header.Get("userId"); got != "365202" {
				t.Fatalf("userId header = %q, want 365202", got)
			}
			if got := req.Header.Get("sessionId"); got != "sess-1" {
				t.Fatalf("sessionId header = %q, want sess-1", got)
			}
			if got := req.Header.Get("projectId"); got != "0" {
				t.Fatalf("projectId header = %q, want 0", got)
			}
			return rdcloudResponse(req, http.StatusOK, `{"name":"No Email"}`), nil
		default:
			t.Fatalf("unexpected srdcloud request: %s", req.URL)
			return nil, nil
		}
	})}
	req := httptest.NewRequest(http.MethodPost, "/auth/rdcloud", strings.NewReader(`{"code":"test-code"}`))
	var got struct {
		Error string `json:"error"`
		Code  string `json:"code"`
	}
	testutil.Call(t, h.RdcloudLogin, req).Want(http.StatusBadRequest).JSON(&got)
	if got.Code != "rdcloud_account_no_email" {
		t.Fatalf("code = %q, want rdcloud_account_no_email", got.Code)
	}
	if requests != 2 {
		t.Fatalf("requests = %d, want token exchange + legacy profile fetch", requests)
	}
}

// With RDCLOUD_CF_TOKEN_URL configured, the handler bridges the OAuth access
// token to the business pair via a Bearer call. The bridge runs before the
// email gate, so a no-email profile still exercises it (DB-independent).
func TestRdcloudLoginCfTokenBridgeWire(t *testing.T) {
	setRdcloudTestEnv(t)
	t.Setenv("RDCLOUD_CF_TOKEN_URL", rdcloudTestCfTokenURL)
	h := newTestHandler(Config{})
	requests := 0
	h.rdcloudOAuthHTTPClient = &http.Client{Transport: rdcloudRoundTripper(func(req *http.Request) (*http.Response, error) {
		requests++
		switch req.URL.String() {
		case rdcloudTestTokenURL:
			return rdcloudResponse(req, http.StatusOK,
				`access_token=oauth-at&uid=365202&ori_session_id=sess-1`), nil
		case rdcloudTestUserinfoURL + "/365202":
			return rdcloudResponse(req, http.StatusOK, `{"name":"No Email"}`), nil
		case rdcloudTestCfTokenURL:
			if req.Header.Get("Authorization") != "Bearer oauth-at" {
				t.Fatal("cf token bridge must present the OAuth access token as Bearer")
			}
			return rdcloudResponse(req, http.StatusOK,
				`{"x_cf_token":"cf-at","x_cf_refresh_token":"cf-rt","x_cf_token_expires_in":"1800"}`), nil
		default:
			t.Fatalf("unexpected srdcloud request: %s", req.URL)
			return nil, nil
		}
	})}
	req := httptest.NewRequest(http.MethodPost, "/auth/rdcloud", strings.NewReader(`{"code":"test-code"}`))
	testutil.Call(t, h.RdcloudLogin, req).Want(http.StatusBadRequest)
	if requests != 3 {
		t.Fatalf("requests = %d, want token + profile + cf bridge", requests)
	}
}

// End-to-end vendor legacy path: uid-keyed profile resolves the account by
// userAccount (an email), the token uid becomes the bound subject, and the
// bridged business lineage (x_cf_token / x_cf_refresh_token) is what gets
// sealed at rest for the central refresher. The uid is synthetic (not the
// operator's real account id): rdcloud_identity.rdcloud_user_id is UNIQUE,
// and a real sign-in on a shared dev database would collide with the fixture.
func TestRdcloudLoginVendorLegacySuccess(t *testing.T) {
	if testHandler == nil || testPool == nil {
		t.Skip("database not available")
	}
	if !rdcloudIdentityTable(t) {
		t.Skip("migration 781 not applied")
	}
	setRdcloudTestEnv(t)
	t.Setenv("RDCLOUD_CF_TOKEN_URL", rdcloudTestCfTokenURL)
	email := "rdcloud-legacy-success@example.com"
	userID := dbfx.User(t, "rdcloud-legacy-success", email)
	t.Cleanup(func() {
		_, _ = testPool.Exec(context.Background(), `DELETE FROM rdcloud_identity WHERE user_id = $1`, userID)
	})
	key := bytes.Repeat([]byte{11}, 32)
	box, err := secretbox.New(key)
	if err != nil {
		t.Fatalf("secretbox: %v", err)
	}
	h := newTestHandler(Config{AllowSignup: true})
	h.Queries = testHandler.Queries
	h.DB = testPool
	h.RdcloudSecretBox = box
	h.rdcloudOAuthHTTPClient = &http.Client{Transport: rdcloudRoundTripper(func(req *http.Request) (*http.Response, error) {
		switch req.URL.String() {
		case rdcloudTestTokenURL:
			return rdcloudResponse(req, http.StatusOK,
				`access_token=oauth-at&uid=900365202&ori_session_id=sess-1`), nil
		case rdcloudTestUserinfoURL + "/900365202":
			if req.Header.Get("Authorization") != "" {
				t.Fatal("legacy profile must not send Bearer")
			}
			return rdcloudResponse(req, http.StatusOK,
				`{"name":"Legacy User","userAccount":"`+email+`"}`), nil
		case rdcloudTestCfTokenURL:
			return rdcloudResponse(req, http.StatusOK,
				`{"x_cf_token":"cf-at","x_cf_refresh_token":"cf-rt","x_cf_token_expires_in":1800}`), nil
		default:
			t.Fatalf("unexpected srdcloud request: %s", req.URL)
			return nil, nil
		}
	})}
	req := httptest.NewRequest(http.MethodPost, "/auth/rdcloud", strings.NewReader(`{"code":"test-code"}`))
	var got LoginResponse
	testutil.Call(t, h.RdcloudLogin, req).Want(http.StatusOK).JSON(&got)
	if got.User.ID != userID || got.User.Email != email {
		t.Fatalf("legacy login resolved the wrong user: %+v", got.User)
	}
	var subject string
	var accessEnc, refreshEnc []byte
	if err := testPool.QueryRow(context.Background(), `
		SELECT rdcloud_user_id, access_token_enc, refresh_token_enc
		FROM rdcloud_identity WHERE user_id = $1`, userID).
		Scan(&subject, &accessEnc, &refreshEnc); err != nil {
		t.Fatalf("read rdcloud_identity: %v", err)
	}
	if subject != "900365202" {
		t.Fatalf("rdcloud_user_id = %q, want the token uid 900365202", subject)
	}
	for _, tc := range []struct {
		name string
		enc  []byte
		want string
	}{{"access", accessEnc, "cf-at"}, {"refresh", refreshEnc, "cf-rt"}} {
		opened, err := box.Open(tc.enc)
		if err != nil || string(opened) != tc.want {
			t.Fatalf("%s token did not seal the bridged business lineage: %v", tc.name, err)
		}
	}
}

func TestRdcloudManualLoginRelay(t *testing.T) {
	setRdcloudTestEnv(t)
	t.Setenv("RDCLOUD_AUTH_URL", "https://srdcloud.example.com/login/oauth/authorize?tenant=dev")
	t.Setenv("RDCLOUD_REDIRECT_URI", "https://srdcloud.example.com/login/oauth-srdcloud-redirect")
	h := newTestHandler(Config{})

	createReq := httptest.NewRequest(http.MethodPost, "/auth/rdcloud/manual-create",
		strings.NewReader(`{"code_challenge":"challenge-1","code_verifier":"verifier-1"}`))
	var created struct {
		LoginID      string `json:"login_id"`
		AuthorizeURL string `json:"authorize_url"`
	}
	testutil.Call(t, h.CreateRdcloudManualLogin, createReq).Want(http.StatusOK).JSON(&created)
	if created.LoginID == "" {
		t.Fatal("manual create returned an empty login_id")
	}
	t.Cleanup(func() { rdcloudManualSessions.Delete(created.LoginID) })

	authorizeURL, err := url.Parse(created.AuthorizeURL)
	if err != nil {
		t.Fatalf("parse authorize URL: %v", err)
	}
	query := authorizeURL.Query()
	if query.Get("tenant") != "dev" || query.Get("client_id") != "test-client" ||
		query.Get("redirect_uri") != "https://srdcloud.example.com/login/oauth-srdcloud-redirect" ||
		query.Get("code_challenge") != "challenge-1" || query.Get("code_challenge_method") != "S256" {
		t.Fatalf("authorize URL lost OAuth parameters: %s", created.AuthorizeURL)
	}
	callback, err := base64.StdEncoding.DecodeString(query.Get("state"))
	if err != nil {
		t.Fatalf("decode relay state: %v", err)
	}
	if string(callback) != "http://127.0.0.1:1/oauth2callback" {
		t.Fatalf("relay callback = %q, want dummy loopback callback", callback)
	}

	submitReq := httptest.NewRequest(http.MethodPost, "/auth/rdcloud/manual-submit",
		strings.NewReader(`{"login_id":"`+created.LoginID+`","code":"code-1"}`))
	testutil.Call(t, h.SubmitRdcloudCode, submitReq).Want(http.StatusOK)

	pollReq := httptest.NewRequest(http.MethodGet,
		"/auth/rdcloud/manual-poll?login_id="+url.QueryEscape(created.LoginID), nil)
	var polled struct {
		Code         string `json:"code"`
		CodeVerifier string `json:"code_verifier"`
		RedirectURI  string `json:"redirect_uri"`
	}
	testutil.Call(t, h.PollRdcloudLoginResult, pollReq).Want(http.StatusOK).JSON(&polled)
	if polled.Code != "code-1" || polled.CodeVerifier != "verifier-1" ||
		polled.RedirectURI != "https://srdcloud.example.com/login/oauth-srdcloud-redirect" {
		t.Fatalf("poll returned the wrong login result: %+v", polled)
	}

	replayReq := httptest.NewRequest(http.MethodGet,
		"/auth/rdcloud/manual-poll?login_id="+url.QueryEscape(created.LoginID), nil)
	testutil.Call(t, h.PollRdcloudLoginResult, replayReq).Want(http.StatusNotFound)
}

// rdcloudLoginWithProfile runs a successful RdcloudLogin against a canned
// userinfo profile and returns the parsed LoginResponse.
func rdcloudLoginWithProfile(t *testing.T, email, profileJSON string) LoginResponse {
	t.Helper()
	setRdcloudTestEnv(t)
	h := newTestHandler(Config{AllowSignup: true})
	h.Queries = testHandler.Queries
	h.rdcloudOAuthHTTPClient = &http.Client{Transport: rdcloudRoundTripper(func(req *http.Request) (*http.Response, error) {
		switch req.URL.String() {
		case rdcloudTestTokenURL:
			return rdcloudResponse(req, http.StatusOK, `{"access_token":"test-token"}`), nil
		case rdcloudTestUserinfoURL:
			return rdcloudResponse(req, http.StatusOK, profileJSON), nil
		default:
			t.Fatalf("unexpected srdcloud OAuth request: %s", req.URL)
			return nil, nil
		}
	})}
	req := httptest.NewRequest(http.MethodPost, "/auth/rdcloud",
		strings.NewReader(`{"code":"test-code"}`))
	var got LoginResponse
	testutil.Call(t, h.RdcloudLogin, req).Want(http.StatusOK).JSON(&got)
	return got
}

func TestRdcloudLoginSyncsGitIdentityOnFirstSignIn(t *testing.T) {
	if testHandler == nil || testPool == nil {
		t.Skip("database not available")
	}
	email := "rdcloud-git-sync@example.com"
	userID := dbfx.User(t, "rdcloud-git-sync", email)
	profile := `{"name":"曾现华","email":"` + email + `"}`

	got := rdcloudLoginWithProfile(t, email, profile)
	if got.User.ID != userID {
		t.Fatalf("resolved user = %q, want %q", got.User.ID, userID)
	}
	if got.User.GitName == nil || *got.User.GitName != "曾现华" {
		t.Fatalf("git_name = %v, want 曾现华", got.User.GitName)
	}
	if got.User.GitEmail == nil || *got.User.GitEmail != email {
		t.Fatalf("git_email = %v, want %s", got.User.GitEmail, email)
	}

	var gitName, gitEmail string
	if err := testPool.QueryRow(context.Background(),
		`SELECT COALESCE(git_name,''), COALESCE(git_email,'') FROM "user" WHERE id = $1`, userID).
		Scan(&gitName, &gitEmail); err != nil {
		t.Fatalf("read git identity: %v", err)
	}
	if gitName != "曾现华" || gitEmail != email {
		t.Fatalf("persisted git identity = %q/%q, want 曾现华/%s", gitName, gitEmail, email)
	}
}

func TestRdcloudLoginPreservesManualGitIdentity(t *testing.T) {
	if testHandler == nil || testPool == nil {
		t.Skip("database not available")
	}
	email := "rdcloud-git-manual@example.com"
	userID := dbfx.User(t, "rdcloud-git-manual", email, testutil.Cols{
		"git_name":  "Manual Name",
		"git_email": "manual@example.com",
	})
	profile := `{"name":"曾现华","email":"` + email + `"}`

	got := rdcloudLoginWithProfile(t, email, profile)
	if got.User.GitName == nil || *got.User.GitName != "Manual Name" {
		t.Fatalf("git_name was overwritten: %v", got.User.GitName)
	}
	if got.User.GitEmail == nil || *got.User.GitEmail != "manual@example.com" {
		t.Fatalf("git_email was overwritten: %v", got.User.GitEmail)
	}

	var gitName, gitEmail string
	if err := testPool.QueryRow(context.Background(),
		`SELECT COALESCE(git_name,''), COALESCE(git_email,'') FROM "user" WHERE id = $1`, userID).
		Scan(&gitName, &gitEmail); err != nil {
		t.Fatalf("read git identity: %v", err)
	}
	if gitName != "Manual Name" || gitEmail != "manual@example.com" {
		t.Fatalf("persisted git identity = %q/%q, want Manual Name/manual@example.com", gitName, gitEmail)
	}
}
