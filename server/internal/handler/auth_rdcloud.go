package handler

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/analytics"
	"github.com/multica-ai/multica/server/internal/auth"
	"github.com/multica-ai/multica/server/internal/logger"
	obsmetrics "github.com/multica-ai/multica/server/internal/metrics"
	"github.com/multica-ai/multica/server/internal/srdcloud"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// srdcloud (研发云) SSO login — the authorization-code sibling of GoogleLogin.
//
// Every endpoint is operator-configured through env and the provider-facing
// surface is isolated in this file:
//
//	RDCLOUD_CLIENT_ID      OAuth client id (also exposed via /api/config)
//	RDCLOUD_CLIENT_SECRET  OAuth client secret (server-side only, never exposed)
//	RDCLOUD_AUTH_URL       browser authorize endpoint (exposed via /api/config)
//	RDCLOUD_TOKEN_URL      authorization-code → token endpoint
//	RDCLOUD_USERINFO_URL   access-token → profile endpoint
//	RDCLOUD_REFRESH_URL    refresh-token → token endpoint (rdcloud_session.go)
//	RDCLOUD_REDIRECT_URI   optional server-side default redirect URI
//
// Wire facts verified against the vendor's own desktop client (CodeFreeSpace
// srdcloud-authentication) and a read-only endpoint probe:
//   - authorize/token are GitHub-style /login/oauth/authorize and
//     /login/oauth/access_token paths on the unified-auth host;
//   - the authorize leg carries a PKCE S256 challenge and the exchange leg
//     replays the code_verifier;
//   - token responses may be JSON, a JSON-encoded string, or form-encoded,
//     and may spell tokens x_cf_token / x_cf_refresh_token with
//     x_cf_token_expires_in (seconds);
//   - the desktop refreshes with grant_type=refresh_x_cf_token against a
//     SEPARATE endpoint (RDCLOUD_REFRESH_URL); the server-side keep-alive
//     loop lives in rdcloud_session.go — Multica sessions outlive the
//     provider access token, and the server owns the single token lineage;
//   - the login-stage profile call presents the OAuth access token as a plain
//     Bearer credential; the signed X-Cf-* business headers only apply after
//     the vendor's business-token handshake, which Multica does not perform.
//
// The flow mirrors Google exactly: the frontend validates the CSRF state,
// posts {code, redirect_uri, code_verifier?} here, and the handler exchanges
// the code, fetches the profile, resolves the Multica user BY EMAIL
// (findOrCreateUser), seals the provider tokens into rdcloud_identity, and
// issues the Multica JWT. Remaining provider differences stay isolated in
// exchangeRdcloudCode / fetchRdcloudUserInfo below; the user-resolution and
// session half is shared.

const (
	rdcloudLoginCodeAccountDisabled     = "account_disabled"
	rdcloudLoginCodeSignupProhibited    = "signup_prohibited"
	rdcloudLoginCodeEmailNotAllowed     = "email_not_allowed"
	rdcloudLoginCodeAccountWithoutEmail = "rdcloud_account_no_email"
	rdcloudLoginCodeInvalidOAuthCode    = "oauth_code_invalid"
)

type RdcloudLoginRequest struct {
	Code        string `json:"code"`
	RedirectURI string `json:"redirect_uri"`
	// CodeVerifier is the PKCE (RFC 7636) verifier bound to the authorize
	// leg's S256 challenge. Optional: gateways without PKCE keep working.
	CodeVerifier string `json:"code_verifier"`
}

// rdcloudTokenResponse accepts the standard OAuth2 token shape and the
// vendor's x_cf_* spellings side by side. Enterprise gateways sometimes wrap
// the payload in a data/result envelope or return it form-encoded;
// parseRdcloudTokenResponse accepts all of those.
// rdcloudSeconds is a seconds count that unmarshals from both JSON numbers
// and the vendor's string-encoded numbers: the real /user cf-token bridge
// returns x_cf_token_expires_in as "1800" (string) while the OAuth token leg
// returns a bare number. null / empty decode to 0 ("unknown").
type rdcloudSeconds int64

func (s *rdcloudSeconds) UnmarshalJSON(data []byte) error {
	text := strings.TrimSpace(string(data))
	if text == "" || text == "null" {
		*s = 0
		return nil
	}
	if strings.HasPrefix(text, "\"") {
		var inner string
		if err := json.Unmarshal(data, &inner); err != nil {
			return err
		}
		text = strings.TrimSpace(inner)
		if text == "" {
			*s = 0
			return nil
		}
	}
	if v, err := strconv.ParseInt(text, 10, 64); err == nil {
		*s = rdcloudSeconds(v)
		return nil
	}
	v, err := strconv.ParseFloat(text, 64)
	if err != nil {
		return fmt.Errorf("rdcloud seconds value %q is not a number", text)
	}
	*s = rdcloudSeconds(int64(v))
	return nil
}

type rdcloudTokenResponse struct {
	AccessToken     string         `json:"access_token"`
	RefreshToken    string         `json:"refresh_token"`
	TokenType       string         `json:"token_type"`
	ExpiresIn       rdcloudSeconds `json:"expires_in"`
	XcfToken        string         `json:"x_cf_token"`
	XcfRefreshToken string         `json:"x_cf_refresh_token"`
	XcfExpiresIn    rdcloudSeconds `json:"x_cf_token_expires_in"`
	// The vendor's unified-auth token response is form-encoded and carries the
	// account id (uid) and the legacy session id (ori_session_id) alongside the
	// OAuth access token. get-user-front is gated on uid and authenticates with
	// userId/sessionId headers, so both must survive parsing.
	UID          string `json:"uid"`
	UserIDAlt    string `json:"userId"`
	SessionID    string `json:"ori_session_id"`
	SessionIDAlt string `json:"sessionId"`
}

// normalize folds the vendor spellings into the standard fields. The business
// token (x_cf_token) wins when both are present: acbackend's environment-mode
// API authenticates with the cf lineage, while the plain OAuth access_token is
// only the SSO/profile credential. x_cf_* absent keeps the standard fields for
// generic OIDC gateways.
func (t *rdcloudTokenResponse) normalize() {
	if strings.TrimSpace(t.XcfToken) != "" {
		t.AccessToken = t.XcfToken
	}
	if strings.TrimSpace(t.XcfRefreshToken) != "" {
		t.RefreshToken = t.XcfRefreshToken
	}
	if t.XcfExpiresIn > 0 {
		t.ExpiresIn = t.XcfExpiresIn
	}
	if strings.TrimSpace(t.UID) == "" {
		t.UID = t.UserIDAlt
	}
	if strings.TrimSpace(t.SessionID) == "" {
		t.SessionID = t.SessionIDAlt
	}
}

// isJSONNull reports a literal JSON null body. Unmarshalling null into a struct
// succeeds and leaves it zero-valued, which would read as "the provider answered,
// the account simply has no email" — a user diagnosis for what is actually a
// malformed provider response.
func isJSONNull(body []byte) bool {
	return strings.TrimSpace(string(body)) == "null"
}

func parseRdcloudTokenResponse(body []byte) (*rdcloudTokenResponse, error) {
	payload := strings.TrimSpace(string(body))
	if payload == "" || payload == "null" {
		return nil, errors.New("srdcloud token response is null")
	}
	// Some gateways JSON-encode the whole payload as a string; unwrap once.
	if strings.HasPrefix(payload, "\"") {
		var inner string
		if err := json.Unmarshal([]byte(payload), &inner); err != nil {
			return nil, err
		}
		payload = strings.TrimSpace(inner)
		if payload == "" || payload == "null" {
			return nil, errors.New("srdcloud token response is null")
		}
	}
	if strings.HasPrefix(payload, "{") {
		return parseRdcloudTokenJSON([]byte(payload))
	}
	return parseRdcloudTokenForm(payload)
}

func parseRdcloudTokenJSON(body []byte) (*rdcloudTokenResponse, error) {
	var direct rdcloudTokenResponse
	if err := json.Unmarshal(body, &direct); err != nil {
		return nil, err
	}
	direct.normalize()
	if strings.TrimSpace(direct.AccessToken) != "" {
		return &direct, nil
	}
	var envelope map[string]json.RawMessage
	if err := json.Unmarshal(body, &envelope); err == nil {
		for _, key := range []string{"data", "result"} {
			raw, ok := envelope[key]
			if !ok {
				continue
			}
			var nested rdcloudTokenResponse
			if json.Unmarshal(raw, &nested) == nil {
				nested.normalize()
				if strings.TrimSpace(nested.AccessToken) != "" {
					return &nested, nil
				}
			}
		}
	}
	return &direct, nil
}

// parseRdcloudTokenForm handles GitHub-style form-encoded token bodies
// (access_token=...&token_type=...&expires_in=...), which the vendor desktop
// client explicitly supports alongside JSON.
func parseRdcloudTokenForm(payload string) (*rdcloudTokenResponse, error) {
	vals, err := url.ParseQuery(payload)
	if err != nil {
		return nil, err
	}
	tok := &rdcloudTokenResponse{
		AccessToken:     vals.Get("access_token"),
		RefreshToken:    vals.Get("refresh_token"),
		TokenType:       vals.Get("token_type"),
		XcfToken:        vals.Get("x_cf_token"),
		XcfRefreshToken: vals.Get("x_cf_refresh_token"),
		UID:             vals.Get("uid"),
		UserIDAlt:       vals.Get("userId"),
		SessionID:       vals.Get("ori_session_id"),
		SessionIDAlt:    vals.Get("sessionId"),
	}
	expiresIn, _ := strconv.ParseInt(strings.TrimSpace(vals.Get("expires_in")), 10, 64)
	tok.ExpiresIn = rdcloudSeconds(expiresIn)
	xcfExpiresIn, _ := strconv.ParseInt(strings.TrimSpace(vals.Get("x_cf_token_expires_in")), 10, 64)
	tok.XcfExpiresIn = rdcloudSeconds(xcfExpiresIn)
	tok.normalize()
	return tok, nil
}

// rdcloudProviderErrorCode extracts the OAuth `error` code from a JSON or
// form-encoded error body.
func rdcloudProviderErrorCode(body []byte) string {
	var tokenErr struct {
		Error string `json:"error"`
	}
	if err := json.Unmarshal(body, &tokenErr); err == nil && tokenErr.Error != "" {
		return tokenErr.Error
	}
	if vals, err := url.ParseQuery(strings.TrimSpace(string(body))); err == nil {
		return vals.Get("error")
	}
	return ""
}

// rdcloudUserInfo accepts the common profile field spellings side by side:
// OIDC (sub/email/name/picture) and the enterprise camelCase variants. The
// accessors pick the first non-empty value so one parser serves whichever
// shape the configured unified-auth endpoint returns.
type rdcloudUserInfo struct {
	Sub         string `json:"sub"`
	UserID      string `json:"userId"`
	UserIDSnake string `json:"user_id"`
	ID          string `json:"id"`
	Email       string `json:"email"`
	Mail        string `json:"mail"`
	Name        string `json:"name"`
	DisplayName string `json:"displayName"`
	NickName    string `json:"nickName"`
	UserName    string `json:"userName"`
	UserAccount string `json:"userAccount"`
	UserEmail   string `json:"userEmail"`
	Picture     string `json:"picture"`
	Avatar      string `json:"avatar"`
	AvatarURL   string `json:"avatarUrl"`
}

func (u *rdcloudUserInfo) subject() string {
	for _, v := range []string{u.Sub, u.UserID, u.UserIDSnake, u.ID} {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

func (u *rdcloudUserInfo) emailAddr() string {
	for _, v := range []string{u.Email, u.Mail, u.UserEmail} {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	// The vendor's get-user-front exposes the login account in userAccount,
	// which is an email address on this unified-auth deployment. Accept it as
	// an email only when it actually looks like one, so a bare login name can
	// never become a Multica identity by accident.
	if strings.Contains(u.UserAccount, "@") {
		return strings.TrimSpace(u.UserAccount)
	}
	return ""
}

func (u *rdcloudUserInfo) displayName() string {
	for _, v := range []string{u.Name, u.DisplayName, u.NickName, u.UserName, u.UserAccount} {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

func (u *rdcloudUserInfo) avatarURL() string {
	for _, v := range []string{u.Picture, u.Avatar, u.AvatarURL} {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

func parseRdcloudUserInfo(body []byte) (*rdcloudUserInfo, error) {
	if isJSONNull(body) {
		return nil, errors.New("srdcloud user info response is null")
	}
	var direct rdcloudUserInfo
	if err := json.Unmarshal(body, &direct); err != nil {
		return nil, err
	}
	if direct.subject() != "" || direct.emailAddr() != "" {
		return &direct, nil
	}
	var envelope map[string]json.RawMessage
	if err := json.Unmarshal(body, &envelope); err == nil {
		for _, key := range []string{"data", "result", "user"} {
			raw, ok := envelope[key]
			if !ok {
				continue
			}
			var nested rdcloudUserInfo
			if json.Unmarshal(raw, &nested) == nil && (nested.subject() != "" || nested.emailAddr() != "") {
				return &nested, nil
			}
		}
	}
	return &direct, nil
}

// rdcloudFieldNames extracts the top-level field NAMES present in a provider
// response (JSON keys or form keys) for safe diagnostics. Values are never
// returned: a token/profile body carries credentials and PII, so only the
// shape is logged to confirm the unified-auth wire format from a real sign-in.
func rdcloudFieldNames(body []byte) []string {
	payload := strings.TrimSpace(string(body))
	if strings.HasPrefix(payload, "\"") {
		var inner string
		if json.Unmarshal([]byte(payload), &inner) == nil {
			payload = strings.TrimSpace(inner)
		}
	}
	if strings.HasPrefix(payload, "{") {
		var m map[string]json.RawMessage
		if json.Unmarshal([]byte(payload), &m) == nil {
			keys := make([]string, 0, len(m))
			for k := range m {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			return keys
		}
		return nil
	}
	if vals, err := url.ParseQuery(payload); err == nil {
		keys := make([]string, 0, len(vals))
		for k := range vals {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		return keys
	}
	return nil
}

// fetchRdcloudVendorProfile mirrors the desktop client's legacy-auth profile
// call: GET {userinfoURL}/{uid} with userId/sessionId/projectId headers, NO
// Bearer credential and NO business signature. The vendor whitelists this
// path as legacy auth (userId+sessionId); the signed X-Cf-* headers apply
// only to business endpoints, not to the login-stage profile fetch.
func (h *Handler) fetchRdcloudVendorProfile(ctx context.Context, userinfoURL, uid, sessionID string) ([]byte, int, error) {
	endpoint := strings.TrimRight(userinfoURL, "/") + "/" + url.PathEscape(uid)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("userId", uid)
	if sessionID != "" {
		req.Header.Set("sessionId", sessionID)
	}
	req.Header.Set("projectId", "0")
	resp, err := h.rdcloudHTTPClient().Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, resp.StatusCode, err
	}
	return body, resp.StatusCode, nil
}

// bridgeRdcloudCfToken exchanges the OAuth access token for the vendor's
// business-token pair (x_cf_token / x_cf_refresh_token) through the legacy
// /api/usercenterbackend/user endpoint (Bearer access token). The central
// refresher rotates x_cf_refresh_token, so this is the lineage Multica seals
// at rest. Best effort: any failure leaves the caller's tokens untouched.
func (h *Handler) bridgeRdcloudCfToken(ctx context.Context, cfTokenURL, accessToken, uid, sessionID string) (*rdcloudTokenResponse, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, cfTokenURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+accessToken)
	req.Header.Set("Accept", "application/json")
	if uid != "" {
		req.Header.Set("userId", uid)
	}
	if sessionID != "" {
		req.Header.Set("sessionId", sessionID)
	}
	resp, err := h.rdcloudHTTPClient().Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, errors.New("rdcloud cf token bridge returned status " + strconv.Itoa(resp.StatusCode))
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	tok, err := parseRdcloudTokenResponse(body)
	if err != nil {
		// Field names only — never values: the body carries credentials.
		return nil, fmt.Errorf("%w (response fields: %v)", err, rdcloudFieldNames(body))
	}
	return tok, nil
}

func writeRdcloudLoginActionableError(w http.ResponseWriter, err error) bool {
	switch {
	case errors.Is(err, auth.ErrTemporarilyDisabledUser):
		writeErrorCode(w, http.StatusForbidden, rdcloudLoginCodeAccountDisabled, auth.TemporarilyDisabledUserError)
	case errors.Is(err, ErrSignupProhibited):
		writeErrorCode(w, http.StatusForbidden, rdcloudLoginCodeSignupProhibited, ErrSignupProhibited.Error())
	case errors.Is(err, ErrEmailNotAllowed):
		writeErrorCode(w, http.StatusForbidden, rdcloudLoginCodeEmailNotAllowed, ErrEmailNotAllowed.Error())
	default:
		var signupErr SignupError
		if !errors.As(err, &signupErr) {
			return false
		}
		writeError(w, http.StatusForbidden, signupErr.Error())
	}
	return true
}

// rdcloudOAuthClient bounds each srdcloud OAuth call, same rationale as
// googleOAuthClient: the API server sets no WriteTimeout.
var rdcloudOAuthClient = &http.Client{Timeout: 15 * time.Second}

func (h *Handler) rdcloudHTTPClient() *http.Client {
	if h.rdcloudOAuthHTTPClient != nil {
		return h.rdcloudOAuthHTTPClient
	}
	return rdcloudOAuthClient
}

func (h *Handler) RdcloudLogin(w http.ResponseWriter, r *http.Request) {
	var req RdcloudLoginRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}

	if req.Code == "" {
		writeError(w, http.StatusBadRequest, "code is required")
		return
	}

	clientID := os.Getenv("RDCLOUD_CLIENT_ID")
	clientSecret := os.Getenv("RDCLOUD_CLIENT_SECRET")
	tokenURL := strings.TrimSpace(os.Getenv("RDCLOUD_TOKEN_URL"))
	userinfoURL := strings.TrimSpace(os.Getenv("RDCLOUD_USERINFO_URL"))
	if clientID == "" || clientSecret == "" || tokenURL == "" || userinfoURL == "" {
		writeFeatureDisabled(w, "rdcloud_login_not_configured", "srdcloud login is not configured")
		return
	}

	redirectURI := req.RedirectURI
	if redirectURI == "" {
		redirectURI = os.Getenv("RDCLOUD_REDIRECT_URI")
	}

	// Exchange authorization code for tokens.
	tokenForm := url.Values{
		"code":          {req.Code},
		"client_id":     {clientID},
		"client_secret": {clientSecret},
		"redirect_uri":  {redirectURI},
		"grant_type":    {"authorization_code"},
	}
	if verifier := strings.TrimSpace(req.CodeVerifier); verifier != "" {
		tokenForm.Set("code_verifier", verifier)
	}
	tokenReq, err := http.NewRequestWithContext(r.Context(), http.MethodPost, tokenURL, strings.NewReader(tokenForm.Encode()))
	if err != nil {
		slog.Error("failed to create rdcloud token request", "error", err)
		writeError(w, http.StatusInternalServerError, "internal error")
		return
	}
	tokenReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	tokenResp, err := h.rdcloudHTTPClient().Do(tokenReq)
	if err != nil {
		slog.Error("rdcloud oauth token exchange failed", "error", err)
		writeError(w, http.StatusBadGateway, "failed to exchange code with srdcloud")
		return
	}
	defer tokenResp.Body.Close()

	tokenBody, err := io.ReadAll(tokenResp.Body)
	if err != nil {
		writeError(w, http.StatusBadGateway, "failed to read srdcloud token response")
		return
	}

	if tokenResp.StatusCode != http.StatusOK {
		// Never log the raw body: a misconfigured gateway can echo request
		// parameters (including the client secret) in error payloads.
		slog.Error("rdcloud oauth token exchange returned error", "status", tokenResp.StatusCode)
		if tokenResp.StatusCode == http.StatusBadRequest && rdcloudProviderErrorCode(tokenBody) == "invalid_grant" {
			writeErrorCode(w, http.StatusBadRequest, rdcloudLoginCodeInvalidOAuthCode, "failed to exchange code with srdcloud")
			return
		}
		writeError(w, http.StatusBadGateway, "failed to exchange code with srdcloud")
		return
	}

	tok, err := parseRdcloudTokenResponse(tokenBody)
	if err != nil {
		writeError(w, http.StatusBadGateway, "failed to parse srdcloud token response")
		return
	}
	if strings.TrimSpace(tok.AccessToken) == "" {
		slog.Error("rdcloud oauth token response has no access token")
		writeError(w, http.StatusBadGateway, "invalid srdcloud token response")
		return
	}

	// Safe diagnostics: record which FIELD NAMES the provider returned (never
	// values) so the unified-auth wire shape can be confirmed from a real
	// sign-in without leaking tokens or PII into logs.
	slog.Info("rdcloud token response fields",
		"fields", rdcloudFieldNames(tokenBody),
		"token_type", tok.TokenType,
		"has_xcf", strings.TrimSpace(tok.XcfToken) != "",
		"has_uid", tok.UID != "", "has_session", tok.SessionID != "")

	// Fetch the user profile. The vendor's unified-auth returns uid +
	// ori_session_id in the token response and gates get-user-front behind
	// legacy header auth (userId/sessionId) on a /{uid} path; a generic OIDC
	// gateway returns only access_token and uses a Bearer userinfo call.
	var userInfoBody []byte
	if strings.TrimSpace(tok.UID) != "" {
		body, status, ferr := h.fetchRdcloudVendorProfile(r.Context(), userinfoURL, tok.UID, tok.SessionID)
		if ferr != nil {
			slog.Error("rdcloud userinfo fetch failed", "error", ferr)
			writeError(w, http.StatusBadGateway, "failed to fetch user info from srdcloud")
			return
		}
		if status != http.StatusOK {
			slog.Error("rdcloud userinfo returned error", "status", status)
			writeError(w, http.StatusBadGateway, "failed to fetch user info from srdcloud")
			return
		}
		userInfoBody = body
	} else {
		userInfoReq, rerr := http.NewRequestWithContext(r.Context(), http.MethodGet, userinfoURL, nil)
		if rerr != nil {
			slog.Error("failed to create rdcloud userinfo request", "error", rerr)
			writeError(w, http.StatusInternalServerError, "internal error")
			return
		}
		userInfoReq.Header.Set("Authorization", "Bearer "+tok.AccessToken)
		userInfoReq.Header.Set("Accept", "application/json")

		userInfoResp, derr := h.rdcloudHTTPClient().Do(userInfoReq)
		if derr != nil {
			slog.Error("rdcloud userinfo fetch failed", "error", derr)
			writeError(w, http.StatusBadGateway, "failed to fetch user info from srdcloud")
			return
		}
		defer userInfoResp.Body.Close()

		if userInfoResp.StatusCode != http.StatusOK {
			slog.Error("rdcloud userinfo returned error", "status", userInfoResp.StatusCode)
			writeError(w, http.StatusBadGateway, "failed to fetch user info from srdcloud")
			return
		}

		userInfoBody, err = io.ReadAll(io.LimitReader(userInfoResp.Body, 1<<20))
		if err != nil {
			writeError(w, http.StatusBadGateway, "failed to read srdcloud user info")
			return
		}
	}

	slog.Info("rdcloud userinfo response fields", "fields", rdcloudFieldNames(userInfoBody))
	profile, err := parseRdcloudUserInfo(userInfoBody)
	if err != nil {
		writeError(w, http.StatusBadGateway, "failed to parse srdcloud user info")
		return
	}
	// The vendor profile may omit a subject; the token's uid is the stable
	// srdcloud account id, so bind it as the subject when absent.
	if profile.subject() == "" && strings.TrimSpace(tok.UID) != "" {
		profile.UserID = tok.UID
	}

	// Bridge the OAuth access token to the vendor's business-token pair so the
	// central refresher owns a refreshable x_cf_refresh_token lineage. Optional
	// and best effort: only when RDCLOUD_CF_TOKEN_URL is configured, and a
	// failure never blocks the sign-in the user just authenticated for.
	// Skip when the exchange already returned the business lineage: the legacy
	// bridge emits a web-session cf pair that acbackend rejects for CLI use.
	cfShaped := strings.TrimSpace(tok.XcfToken) != "" || tok.TokenType == "cf_token"
	if cfTokenURL := strings.TrimSpace(os.Getenv("RDCLOUD_CF_TOKEN_URL")); cfTokenURL != "" && strings.TrimSpace(tok.AccessToken) != "" && !cfShaped {
		bridged, berr := h.bridgeRdcloudCfToken(r.Context(), cfTokenURL, tok.AccessToken, tok.UID, tok.SessionID)
		switch {
		case berr != nil:
			slog.Warn("rdcloud cf token bridge failed; keeping exchanged tokens", "error", berr)
		case bridged != nil:
			slog.Info("rdcloud cf token bridge",
				"has_access", strings.TrimSpace(bridged.AccessToken) != "",
				"has_refresh", strings.TrimSpace(bridged.RefreshToken) != "")
			if strings.TrimSpace(bridged.AccessToken) != "" {
				tok.AccessToken = bridged.AccessToken
			}
			if strings.TrimSpace(bridged.RefreshToken) != "" {
				tok.RefreshToken = bridged.RefreshToken
			}
			if bridged.ExpiresIn > 0 {
				tok.ExpiresIn = bridged.ExpiresIn
			}
		}
	}

	email := strings.ToLower(profile.emailAddr())
	if email == "" {
		writeErrorCode(w, http.StatusBadRequest, rdcloudLoginCodeAccountWithoutEmail, "srdcloud did not provide an email address for this sign-in")
		return
	}

	if auth.IsTemporarilyDisabledUserEmail(email) {
		writeErrorCode(w, http.StatusForbidden, rdcloudLoginCodeAccountDisabled, auth.TemporarilyDisabledUserError)
		return
	}

	user, isNew, err := h.findOrCreateUser(r.Context(), email)
	if err != nil {
		if writeRdcloudLoginActionableError(w, err) {
			return
		}
		slog.Warn("rdcloud login user lookup or creation failed", append(logger.RequestAttrs(r), "error", err, "email", email)...)
		writeError(w, http.StatusInternalServerError, "failed to create user")
		return
	}
	if isNew {
		evt := analytics.Signup(uuidToString(user.ID), user.Email, signupSourceFromRequest(r))
		evt.Properties["auth_method"] = "rdcloud"
		obsmetrics.RecordEvent(h.Analytics, h.Metrics, evt)
	}

	// Update name and avatar from the srdcloud profile if the user was just
	// created (default name is email prefix) or has no avatar yet.
	needsUpdate := false
	newName := user.Name
	newAvatar := user.AvatarUrl

	if profileName := profile.displayName(); profileName != "" && user.Name == strings.Split(email, "@")[0] {
		newName = profileName
		needsUpdate = true
	}
	if avatar := profile.avatarURL(); avatar != "" && !user.AvatarUrl.Valid {
		newAvatar = pgtype.Text{String: avatar, Valid: true}
		needsUpdate = true
	}

	// Auto-sync the Git commit identity from the srdcloud profile on sign-in so
	// agents attributing commits / PRs to this user have a name and email
	// without manual configuration. SyncGitIdentity only fills empty fields and
	// never clobbers an explicit manual override or a linked GitHub identity.
	gitSync := srdcloud.SyncGitIdentity(srdcloud.GitIdentitySyncInput{
		CurrentGitName:  user.GitName.String,
		CurrentGitEmail: user.GitEmail.String,
		GithubLinked:    user.GithubUserID.Valid,
		DisplayName:     profile.displayName(),
		Email:           email,
	})
	newGitName := user.GitName
	newGitEmail := user.GitEmail
	if gitSync.GitName != "" {
		newGitName = pgtype.Text{String: gitSync.GitName, Valid: true}
		needsUpdate = true
	}
	if gitSync.GitEmail != "" {
		newGitEmail = pgtype.Text{String: gitSync.GitEmail, Valid: true}
		needsUpdate = true
	}

	if needsUpdate {
		updated, err := h.Queries.UpdateUser(r.Context(), db.UpdateUserParams{
			ID:        user.ID,
			Name:      newName,
			AvatarUrl: newAvatar,
			GitName:   newGitName,
			GitEmail:  newGitEmail,
		})
		if err == nil {
			user = updated
		}
	}

	// Bind the provider identity and seal the tokens at rest. Best effort:
	// a persistence failure must not lock the user out of the session they
	// just authenticated for.
	h.persistRdcloudIdentity(r.Context(), user, profile, tok)

	// Seed the 研发云 MCP personal connection from this SSO identity so agents
	// can act as the user without a separate OAuth connect click.
	h.provisionRdcloudPersonalApps(r.Context(), user.ID)

	// Plan A: asynchronously provision the user's container runtime host.
	// Never blocks or fails the login — the reconciler retries on its tick.
	if h.RuntimeHosts != nil {
		uid := user.ID
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
			defer cancel()
			if err := h.RuntimeHosts.EnsureHostsForUser(ctx, uid); err != nil {
				slog.Warn("runtime host provisioning after login failed", "user_id", uuidToString(uid), "error", err)
			}
		}()
	}

	tokenString, err := h.issueJWT(user)
	if err != nil {
		if writeRdcloudLoginActionableError(w, err) {
			return
		}
		slog.Warn("rdcloud login failed", append(logger.RequestAttrs(r), "error", err, "email", email)...)
		writeError(w, http.StatusInternalServerError, "failed to generate token")
		return
	}

	if err := auth.SetAuthCookies(w, tokenString); err != nil {
		slog.Warn("failed to set auth cookies", "error", err)
	}

	if h.CFSigner != nil {
		for _, cookie := range h.CFSigner.SignedCookies(time.Now().Add(72 * time.Hour)) {
			http.SetCookie(w, cookie)
		}
	}

	slog.Info("user logged in via rdcloud", append(logger.RequestAttrs(r), "user_id", uuidToString(user.ID), "email", user.Email)...)
	writeJSON(w, http.StatusOK, LoginResponse{
		Token: tokenString,
		User:  h.userToResponse(user),
	})
}

// persistRdcloudIdentity upserts the user's srdcloud binding. Provider tokens
// are sealed with RdcloudSecretBox; when no at-rest key is configured the
// token columns stay NULL — plaintext tokens are never written. A fresh
// sign-in always resets the lifecycle to 'active' with a new keep-alive
// clock: it establishes a NEW token lineage, superseding any expired one.
// A subject already bound to a different Multica user violates the
// rdcloud_user_id unique constraint; that is logged and skipped, never
// merged silently.
func (h *Handler) persistRdcloudIdentity(ctx context.Context, user db.User, profile *rdcloudUserInfo, tok *rdcloudTokenResponse) {
	if h.DB == nil {
		return
	}
	subject := profile.subject()
	if subject == "" {
		subject = strings.ToLower(profile.emailAddr())
	}
	if subject == "" {
		return
	}

	var accessEnc, refreshEnc []byte
	if h.RdcloudSecretBox != nil {
		if tok.AccessToken != "" {
			sealed, err := h.RdcloudSecretBox.Seal([]byte(tok.AccessToken))
			if err != nil {
				slog.Warn("rdcloud access token sealing failed; skipping token persistence", "user_id", uuidToString(user.ID), "error", err)
				return
			}
			accessEnc = sealed
		}
		if tok.RefreshToken != "" {
			sealed, err := h.RdcloudSecretBox.Seal([]byte(tok.RefreshToken))
			if err != nil {
				slog.Warn("rdcloud refresh token sealing failed; skipping token persistence", "user_id", uuidToString(user.ID), "error", err)
				return
			}
			refreshEnc = sealed
		}
	}

	var expiresAt any
	if tok.ExpiresIn > 0 {
		expiresAt = time.Now().Add(time.Duration(tok.ExpiresIn) * time.Second)
	}

	_, err := h.DB.Exec(ctx, `
		INSERT INTO rdcloud_identity (user_id, rdcloud_user_id, email, access_token_enc, refresh_token_enc, token_expires_at, status, last_refresh_at, updated_at)
		VALUES ($1, $2, $3, $4, $5, $6, 'active', now(), now())
		ON CONFLICT (user_id) DO UPDATE SET
			rdcloud_user_id = EXCLUDED.rdcloud_user_id,
			email = EXCLUDED.email,
			access_token_enc = EXCLUDED.access_token_enc,
			refresh_token_enc = EXCLUDED.refresh_token_enc,
			token_expires_at = EXCLUDED.token_expires_at,
			status = 'active',
			last_refresh_at = now(),
			updated_at = now()`,
		user.ID, subject, user.Email, accessEnc, refreshEnc, expiresAt)
	if err != nil {
		slog.Warn("rdcloud identity persistence failed", "user_id", uuidToString(user.ID), "error", err)
	}
}

// ---------------------------------------------------------------------------
// Manual login relay — server-side bridge for environments where the browser
// callback cannot reach the requester (SSH-only machines, containers, cross-
// device QR scan). The vendor relay only validates the callback URL FORMAT
// (http://127.0.0.1:<port>/oauth2callback), not reachability, so a dummy
// loopback address passes validation. The code travels via a server-side
// pending-session store: the requester polls, the submitter posts.
// ---------------------------------------------------------------------------

// rdcloudManualLoginTTL bounds how long a pending session lives before it is
// garbage-collected. OAuth codes are short-lived (minutes), so 10 minutes is
// generous; the session is single-use regardless.
const rdcloudManualLoginTTL = 10 * time.Minute

// rdcloudManualSession holds the authorize-leg parameters and the PKCE
// verifier so the code exchange can replay them when the code arrives.
type rdcloudManualSession struct {
	AuthURL       string
	ClientID      string
	RedirectURI   string
	CodeChallenge string
	CodeVerifier  string
	Code          string // set by SubmitRdcloudCode; consumed once by PollRdcloudLoginResult
	ExpiresAt     time.Time
}

var rdcloudManualSessions sync.Map // login_id (string) → *rdcloudManualSession

// CreateRdcloudManualLogin starts a manual login session. The caller sends
// the authorize-leg parameters it already computed (PKCE challenge, vendor
// redirect_uri, etc.) plus the PKCE verifier; the server stores them and
// returns a login_id the caller uses to poll for the code.
func (h *Handler) CreateRdcloudManualLogin(w http.ResponseWriter, r *http.Request) {
	clientID := os.Getenv("RDCLOUD_CLIENT_ID")
	authURL := strings.TrimSpace(os.Getenv("RDCLOUD_AUTH_URL"))
	redirectURI := strings.TrimSpace(os.Getenv("RDCLOUD_REDIRECT_URI"))
	if clientID == "" || authURL == "" || redirectURI == "" {
		writeFeatureDisabled(w, "rdcloud_login_not_configured", "srdcloud login is not configured")
		return
	}

	var req struct {
		CodeChallenge string `json:"code_challenge"`
		CodeVerifier  string `json:"code_verifier"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if req.CodeChallenge == "" || req.CodeVerifier == "" {
		writeError(w, http.StatusBadRequest, "code_challenge and code_verifier are required")
		return
	}

	loginID := uuid.NewString()
	sess := &rdcloudManualSession{
		AuthURL:       authURL,
		ClientID:      clientID,
		RedirectURI:   redirectURI,
		CodeChallenge: req.CodeChallenge,
		CodeVerifier:  req.CodeVerifier,
		ExpiresAt:     time.Now().Add(rdcloudManualLoginTTL),
	}
	rdcloudManualSessions.Store(loginID, sess)

	// Build the full authorize URL for the QR page / CLI to display.
	authorizeURL := authURL
	if strings.Contains(authURL, "?") {
		authorizeURL += "&"
	} else {
		authorizeURL += "?"
	}
	authorizeURL += url.Values{
		"client_id":             {clientID},
		"redirect_uri":          {redirectURI},
		"response_type":         {"code"},
		"state":                 {base64.StdEncoding.EncodeToString([]byte("http://127.0.0.1:1/oauth2callback"))},
		"code_challenge":        {req.CodeChallenge},
		"code_challenge_method": {"S256"},
	}.Encode()

	writeJSON(w, http.StatusOK, map[string]string{
		"login_id":      loginID,
		"authorize_url": authorizeURL,
	})
}

// SubmitRdcloudCode receives the authorization code from the browser (via
// the Web QR page) and binds it to a pending login session. The requester
// polls LoginResult to pick it up.
func (h *Handler) SubmitRdcloudCode(w http.ResponseWriter, r *http.Request) {
	var req struct {
		LoginID string `json:"login_id"`
		Code    string `json:"code"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if req.LoginID == "" || req.Code == "" {
		writeError(w, http.StatusBadRequest, "login_id and code are required")
		return
	}

	v, ok := rdcloudManualSessions.Load(req.LoginID)
	if !ok {
		writeError(w, http.StatusNotFound, "login session not found or expired")
		return
	}
	sess := v.(*rdcloudManualSession)
	if time.Now().After(sess.ExpiresAt) {
		rdcloudManualSessions.Delete(req.LoginID)
		writeError(w, http.StatusGone, "login session expired")
		return
	}
	sess.Code = req.Code
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// PollRdcloudLoginResult lets the requester (Web page or CLI) check whether
// the code has been submitted. Returns 200 with the code + verifier on first
// successful poll; the session is consumed (deleted) so the code is single-use.
func (h *Handler) PollRdcloudLoginResult(w http.ResponseWriter, r *http.Request) {
	loginID := r.URL.Query().Get("login_id")
	if loginID == "" {
		writeError(w, http.StatusBadRequest, "login_id is required")
		return
	}

	v, ok := rdcloudManualSessions.Load(loginID)
	if !ok {
		writeError(w, http.StatusNotFound, "login session not found or expired")
		return
	}
	sess := v.(*rdcloudManualSession)
	if time.Now().After(sess.ExpiresAt) {
		rdcloudManualSessions.Delete(loginID)
		writeError(w, http.StatusGone, "login session expired")
		return
	}
	if sess.Code == "" {
		// Code not yet submitted; return empty so the poller keeps waiting.
		writeJSON(w, http.StatusOK, map[string]string{})
		return
	}

	// Consume: delete the session so the code cannot be replayed.
	rdcloudManualSessions.Delete(loginID)
	writeJSON(w, http.StatusOK, map[string]string{
		"code":          sess.Code,
		"code_verifier": sess.CodeVerifier,
		"redirect_uri":  sess.RedirectURI,
	})
}
