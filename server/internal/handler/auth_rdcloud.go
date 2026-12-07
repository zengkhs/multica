package handler

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/analytics"
	"github.com/multica-ai/multica/server/internal/auth"
	"github.com/multica-ai/multica/server/internal/logger"
	obsmetrics "github.com/multica-ai/multica/server/internal/metrics"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// srdcloud (研发云) SSO login — the authorization-code sibling of GoogleLogin.
//
// The unified-auth protocol details (P1 in the adaptation plan) are not final,
// so every endpoint is operator-configured through env and the provider-facing
// surface is isolated in this file:
//
//	RDCLOUD_CLIENT_ID      OAuth client id (also exposed via /api/config)
//	RDCLOUD_CLIENT_SECRET  OAuth client secret (server-side only, never exposed)
//	RDCLOUD_AUTH_URL       browser authorize endpoint (exposed via /api/config)
//	RDCLOUD_TOKEN_URL      authorization-code → token endpoint
//	RDCLOUD_USERINFO_URL   access-token → profile endpoint
//	RDCLOUD_REDIRECT_URI   optional server-side default redirect URI
//
// The flow mirrors Google exactly: the frontend validates the CSRF state,
// posts {code, redirect_uri} here, and the handler exchanges the code, fetches
// the profile, resolves the Multica user BY EMAIL (findOrCreateUser), seals
// the provider tokens into rdcloud_identity, and issues the Multica JWT. A
// future CAS-style variant only needs to replace exchangeRdcloudCode /
// fetchRdcloudUserInfo below; the user-resolution and session half is shared.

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
}

// rdcloudTokenResponse is the standard OAuth2 token shape. Enterprise
// gateways sometimes wrap it in a data/result envelope; parseRdcloudTokenResponse
// accepts both.
type rdcloudTokenResponse struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	TokenType    string `json:"token_type"`
	ExpiresIn    int64  `json:"expires_in"`
}

// isJSONNull reports a literal JSON null body. Unmarshalling null into a struct
// succeeds and leaves it zero-valued, which would read as "the provider answered,
// the account simply has no email" — a user diagnosis for what is actually a
// malformed provider response.
func isJSONNull(body []byte) bool {
	return strings.TrimSpace(string(body)) == "null"
}

func parseRdcloudTokenResponse(body []byte) (*rdcloudTokenResponse, error) {
	if isJSONNull(body) {
		return nil, errors.New("srdcloud token response is null")
	}
	var direct rdcloudTokenResponse
	if err := json.Unmarshal(body, &direct); err != nil {
		return nil, err
	}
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
			if json.Unmarshal(raw, &nested) == nil && strings.TrimSpace(nested.AccessToken) != "" {
				return &nested, nil
			}
		}
	}
	return &direct, nil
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
	for _, v := range []string{u.Email, u.Mail} {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

func (u *rdcloudUserInfo) displayName() string {
	for _, v := range []string{u.Name, u.DisplayName, u.NickName, u.UserName} {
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
		var tokenErr struct {
			Error string `json:"error"`
		}
		if err := json.Unmarshal(tokenBody, &tokenErr); err == nil &&
			tokenResp.StatusCode == http.StatusBadRequest && tokenErr.Error == "invalid_grant" {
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

	// Fetch the user profile.
	userInfoReq, err := http.NewRequestWithContext(r.Context(), http.MethodGet, userinfoURL, nil)
	if err != nil {
		slog.Error("failed to create rdcloud userinfo request", "error", err)
		writeError(w, http.StatusInternalServerError, "internal error")
		return
	}
	userInfoReq.Header.Set("Authorization", "Bearer "+tok.AccessToken)
	userInfoReq.Header.Set("Accept", "application/json")

	userInfoResp, err := h.rdcloudHTTPClient().Do(userInfoReq)
	if err != nil {
		slog.Error("rdcloud userinfo fetch failed", "error", err)
		writeError(w, http.StatusBadGateway, "failed to fetch user info from srdcloud")
		return
	}
	defer userInfoResp.Body.Close()

	if userInfoResp.StatusCode != http.StatusOK {
		slog.Error("rdcloud userinfo returned error", "status", userInfoResp.StatusCode)
		writeError(w, http.StatusBadGateway, "failed to fetch user info from srdcloud")
		return
	}

	userInfoBody, err := io.ReadAll(io.LimitReader(userInfoResp.Body, 1<<20))
	if err != nil {
		writeError(w, http.StatusBadGateway, "failed to read srdcloud user info")
		return
	}
	profile, err := parseRdcloudUserInfo(userInfoBody)
	if err != nil {
		writeError(w, http.StatusBadGateway, "failed to parse srdcloud user info")
		return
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

	if needsUpdate {
		updated, err := h.Queries.UpdateUser(r.Context(), db.UpdateUserParams{
			ID:        user.ID,
			Name:      newName,
			AvatarUrl: newAvatar,
		})
		if err == nil {
			user = updated
		}
	}

	// Bind the provider identity and seal the tokens at rest. Best effort:
	// a persistence failure must not lock the user out of the session they
	// just authenticated for.
	h.persistRdcloudIdentity(r.Context(), user, profile, tok)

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
// token columns stay NULL — plaintext tokens are never written. A subject
// already bound to a different Multica user violates the rdcloud_user_id
// unique constraint; that is logged and skipped, never merged silently.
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
		INSERT INTO rdcloud_identity (user_id, rdcloud_user_id, email, access_token_enc, refresh_token_enc, token_expires_at, updated_at)
		VALUES ($1, $2, $3, $4, $5, $6, now())
		ON CONFLICT (user_id) DO UPDATE SET
			rdcloud_user_id = EXCLUDED.rdcloud_user_id,
			email = EXCLUDED.email,
			access_token_enc = EXCLUDED.access_token_enc,
			refresh_token_enc = EXCLUDED.refresh_token_enc,
			token_expires_at = EXCLUDED.token_expires_at,
			updated_at = now()`,
		user.ID, subject, user.Email, accessEnc, refreshEnc, expiresAt)
	if err != nil {
		slog.Warn("rdcloud identity persistence failed", "user_id", uuidToString(user.ID), "error", err)
	}
}