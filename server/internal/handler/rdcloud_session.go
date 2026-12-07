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

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/multica-ai/multica/server/internal/inbox"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/pkg/dbid"
)

// Central srdcloud (研发云) token lifecycle — the server is the ONE refresh
// authority for every bound account.
//
// Why central: the vendor rotates the refresh token on every refresh (the old
// value dies immediately) and grants a 7-day sliding window, while the access
// token lives ~30 minutes. Run-mode codefree-o never refreshes anything
// itself, so if the daemon and the server both refreshed, they would
// invalidate each other's lineage. rdcloud_identity is therefore the single
// source of truth: this file keeps it alive, and every consumer (status API,
// later the MCP seeding and runtime credential injection) reads from it.
//
// Cadence (verified vendor parameters):
//   - tick every 5 minutes;
//   - refresh when the access token expires within 10 minutes (lead > tick,
//     so a live access token never lapses between ticks);
//   - otherwise refresh at least every 24 hours — the daily keep-alive that
//     keeps the 7-day sliding refresh window from closing on idle accounts.
//
// Failure policy: a rejected refresh (invalid_grant / 401 / 403) marks the
// identity 'expired', clears the dead tokens and notifies the user's inbox;
// the UI then offers a srdcloud re-login WITHOUT touching the Multica
// session. Every other failure is transient and retried on the next tick.
// The rotated pair is saved under a detached context so a graceful shutdown
// mid-sweep can never lose the only copy of the new refresh token.
//
// Multi-replica safety: each identity is refreshed inside its own short
// transaction holding SELECT ... FOR UPDATE SKIP LOCKED on the row, so a
// second replica skips whatever the first one is already refreshing.
//
// Configuration: RDCLOUD_REFRESH_URL is a SEPARATE env from RDCLOUD_TOKEN_URL
// because the vendor's refresh endpoint (/api/usercenterbackend/oauth/
// access_token, grant_type=refresh_x_cf_token) is not the SSO code-exchange
// endpoint (/login/oauth/access_token). Missing refresh config or at-rest key
// disables the refresher with one log line; login itself is unaffected.

const (
	rdcloudIdentityActive  = "active"
	rdcloudIdentityExpired = "expired"

	rdcloudRefreshTick = 5 * time.Minute
	// Lead must exceed the tick interval so an access token is always
	// refreshed before it lapses, even with tick jitter.
	rdcloudRefreshLead = 10 * time.Minute
	rdcloudKeepAlive   = 24 * time.Hour
	rdcloudRefreshBatch = 50

	inboxTypeRdcloudAuthExpired = "rdcloud_auth_expired"
)

// RdcloudStatusResponse is the read-only lifecycle view for the UI. It never
// triggers a refresh: the banner polls cheaply, the sweeper owns mutations.
type RdcloudStatusResponse struct {
	Bound     bool   `json:"bound"`
	Status    string `json:"status,omitempty"`
	ExpiresAt string `json:"expires_at,omitempty"`
}

// GetRdcloudStatus reports the caller's srdcloud binding. bound=false means
// the user never signed in through srdcloud on this deployment (or tokens
// were never stored); the UI stays silent for them.
func (h *Handler) GetRdcloudStatus(w http.ResponseWriter, r *http.Request) {
	userID, ok := requireUserID(w, r)
	if !ok {
		return
	}
	resp := RdcloudStatusResponse{}
	if h.DB != nil {
		var status string
		var expires pgtype.Timestamptz
		err := h.DB.QueryRow(r.Context(),
			`SELECT status, token_expires_at FROM rdcloud_identity WHERE user_id = $1`,
			parseUUID(userID)).Scan(&status, &expires)
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			// Not bound: leave resp zero-valued.
		case err != nil:
			slog.Warn("rdcloud status lookup failed", "user_id", userID, "error", err)
			writeError(w, http.StatusInternalServerError, "failed to load srdcloud status")
			return
		default:
			resp.Bound = true
			resp.Status = status
			if expires.Valid {
				resp.ExpiresAt = expires.Time.UTC().Format(time.RFC3339)
			}
		}
	}
	writeJSON(w, http.StatusOK, resp)
}

// RunRdcloudTokenRefresher is the background keep-alive loop, started from
// main.go alongside the other sweepers. It returns immediately (one log line)
// when the deployment has no refresh endpoint configured or no at-rest key —
// in both cases there are no stored tokens to keep alive.
func (h *Handler) RunRdcloudTokenRefresher(ctx context.Context, pool *pgxpool.Pool) {
	refreshURL := strings.TrimSpace(os.Getenv("RDCLOUD_REFRESH_URL"))
	clientID := os.Getenv("RDCLOUD_CLIENT_ID")
	clientSecret := os.Getenv("RDCLOUD_CLIENT_SECRET")
	if refreshURL == "" || clientID == "" || clientSecret == "" || h.RdcloudSecretBox == nil || pool == nil {
		slog.Info("rdcloud token refresher disabled",
			"refresh_url_configured", refreshURL != "",
			"client_configured", clientID != "" && clientSecret != "",
			"secret_box_configured", h.RdcloudSecretBox != nil)
		return
	}
	slog.Info("rdcloud token refresher started", "interval", rdcloudRefreshTick.String())
	// Sweep once at startup: tokens may have lapsed while the server was down.
	h.sweepRdcloudRefresh(ctx, pool, refreshURL, clientID, clientSecret)
	ticker := time.NewTicker(rdcloudRefreshTick)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			h.sweepRdcloudRefresh(ctx, pool, refreshURL, clientID, clientSecret)
		}
	}
}

// rdcloudDuePredicate is shared by the candidate scan and the locked re-check
// so a row another replica just refreshed is not refreshed again. In BOTH
// queries $1 = lead seconds and $2 = keep-alive seconds; the locked re-check
// binds the user ID as $3 so the placeholder numbers never shift.
const rdcloudDuePredicate = `(
	(token_expires_at IS NOT NULL AND token_expires_at <= now() + ($1::int * interval '1 second'))
	OR last_refresh_at IS NULL
	OR last_refresh_at <= now() - ($2::int * interval '1 second')
)`

func (h *Handler) sweepRdcloudRefresh(ctx context.Context, pool *pgxpool.Pool, refreshURL, clientID, clientSecret string) {
	leadSecs := int32(rdcloudRefreshLead / time.Second)
	keepAliveSecs := int32(rdcloudKeepAlive / time.Second)
	rows, err := pool.Query(ctx, `
		SELECT user_id FROM rdcloud_identity
		WHERE status = 'active' AND refresh_token_enc IS NOT NULL AND `+rdcloudDuePredicate+`
		ORDER BY token_expires_at ASC NULLS FIRST
		LIMIT $3`, leadSecs, keepAliveSecs, rdcloudRefreshBatch)
	if err != nil {
		if ctx.Err() == nil {
			slog.Warn("rdcloud refresh candidate scan failed", "error", err)
		}
		return
	}
	var ids []pgtype.UUID
	for rows.Next() {
		var id pgtype.UUID
		if err := rows.Scan(&id); err == nil {
			ids = append(ids, id)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		slog.Warn("rdcloud refresh candidate scan failed", "error", err)
		return
	}
	for _, id := range ids {
		if ctx.Err() != nil {
			return
		}
		h.refreshRdcloudIdentity(ctx, pool, id, refreshURL, clientID, clientSecret)
	}
}

type rdcloudRefreshOutcome int

const (
	rdcloudRefreshOK rdcloudRefreshOutcome = iota
	// The provider definitively rejected the refresh credential: only a fresh
	// sign-in can restore the lineage.
	rdcloudRefreshRejected
	// Network / gateway / malformed response: retry next tick.
	rdcloudRefreshTransient
)

// refreshRdcloudIdentity refreshes one account under a row lock. The HTTP
// call happens inside the transaction on purpose: the lock is what prevents
// two replicas from rotating the same lineage, and it is bounded by the
// 15-second OAuth client timeout.
func (h *Handler) refreshRdcloudIdentity(ctx context.Context, pool *pgxpool.Pool, userID pgtype.UUID, refreshURL, clientID, clientSecret string) {
	tx, err := pool.Begin(ctx)
	if err != nil {
		slog.Warn("rdcloud refresh tx begin failed", "user_id", uuidToString(userID), "error", err)
		return
	}
	defer tx.Rollback(context.WithoutCancel(ctx))

	leadSecs := int32(rdcloudRefreshLead / time.Second)
	keepAliveSecs := int32(rdcloudKeepAlive / time.Second)
	var refreshEnc []byte
	err = tx.QueryRow(ctx, `
		SELECT refresh_token_enc FROM rdcloud_identity
		WHERE user_id = $3 AND status = 'active' AND refresh_token_enc IS NOT NULL
		  AND `+rdcloudDuePredicate+`
		FOR UPDATE SKIP LOCKED`, leadSecs, keepAliveSecs, userID).Scan(&refreshEnc)
	if errors.Is(err, pgx.ErrNoRows) {
		// Not due any more, or another replica holds the lock. Either way: skip.
		return
	}
	if err != nil {
		slog.Warn("rdcloud refresh lock failed", "user_id", uuidToString(userID), "error", err)
		return
	}
	refreshPlain, err := h.RdcloudSecretBox.Open(refreshEnc)
	if err != nil {
		slog.Warn("rdcloud refresh token unseal failed", "user_id", uuidToString(userID), "error", err)
		return
	}

	tok, outcome := h.postRdcloudRefresh(ctx, refreshURL, clientID, clientSecret, string(refreshPlain))

	// The rotated refresh token exists only in this response; save it under a
	// detached context so server shutdown cannot roll it back into oblivion.
	saveCtx, cancelSave := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancelSave()

	switch outcome {
	case rdcloudRefreshOK:
		newRefresh := tok.RefreshToken
		if strings.TrimSpace(newRefresh) == "" {
			// Standard OAuth semantics: an absent refresh token means the old
			// one stays valid. Never blank the lineage on a partial response.
			newRefresh = string(refreshPlain)
		}
		accessEnc, err := h.RdcloudSecretBox.Seal([]byte(tok.AccessToken))
		if err != nil {
			slog.Warn("rdcloud refreshed access token sealing failed", "user_id", uuidToString(userID), "error", err)
			return
		}
		refreshEncNew, err := h.RdcloudSecretBox.Seal([]byte(newRefresh))
		if err != nil {
			slog.Warn("rdcloud refreshed refresh token sealing failed", "user_id", uuidToString(userID), "error", err)
			return
		}
		var expiresAt any
		if tok.ExpiresIn > 0 {
			expiresAt = time.Now().Add(time.Duration(tok.ExpiresIn) * time.Second)
		}
		if _, err := tx.Exec(saveCtx, `
			UPDATE rdcloud_identity SET
				access_token_enc = $2,
				refresh_token_enc = $3,
				token_expires_at = $4,
				status = 'active',
				last_refresh_at = now(),
				updated_at = now()
			WHERE user_id = $1`,
			userID, accessEnc, refreshEncNew, expiresAt); err != nil {
			slog.Warn("rdcloud refreshed token save failed", "user_id", uuidToString(userID), "error", err)
			return
		}
		if err := tx.Commit(saveCtx); err != nil {
			slog.Warn("rdcloud refreshed token commit failed", "user_id", uuidToString(userID), "error", err)
			return
		}
		slog.Info("rdcloud token refreshed", "user_id", uuidToString(userID))

	case rdcloudRefreshRejected:
		if _, err := tx.Exec(saveCtx, `
			UPDATE rdcloud_identity SET
				status = 'expired',
				access_token_enc = NULL,
				refresh_token_enc = NULL,
				token_expires_at = NULL,
				updated_at = now()
			WHERE user_id = $1`, userID); err != nil {
			slog.Warn("rdcloud expired-mark failed", "user_id", uuidToString(userID), "error", err)
			return
		}
		if err := tx.Commit(saveCtx); err != nil {
			slog.Warn("rdcloud expired-mark commit failed", "user_id", uuidToString(userID), "error", err)
			return
		}
		slog.Warn("rdcloud refresh rejected; identity marked expired", "user_id", uuidToString(userID))
		h.notifyRdcloudAuthExpired(context.WithoutCancel(ctx), userID)

	default:
		// Transient: leave the row untouched; the next tick retries. The
		// rollback in defer releases the row lock.
		slog.Warn("rdcloud token refresh transient failure; will retry", "user_id", uuidToString(userID))
	}
}

// postRdcloudRefresh performs the vendor's refresh grant. The request is a
// plain form POST (no business signature — verified against the desktop
// client); the response reuses the SSO parser, which already accepts JSON,
// JSON-encoded strings, form bodies and the x_cf_* spellings.
func (h *Handler) postRdcloudRefresh(ctx context.Context, refreshURL, clientID, clientSecret, refreshToken string) (*rdcloudTokenResponse, rdcloudRefreshOutcome) {
	form := url.Values{
		"grant_type":         {"refresh_x_cf_token"},
		"client_id":          {clientID},
		"client_secret":     {clientSecret},
		"x_cf_refresh_token": {refreshToken},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, refreshURL, strings.NewReader(form.Encode()))
	if err != nil {
		slog.Warn("rdcloud refresh request build failed", "error", err)
		return nil, rdcloudRefreshTransient
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	resp, err := h.rdcloudHTTPClient().Do(req)
	if err != nil {
		if ctx.Err() == nil {
			slog.Warn("rdcloud refresh request failed", "error", err)
		}
		return nil, rdcloudRefreshTransient
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, rdcloudRefreshTransient
	}
	// Never log the body: a misconfigured gateway can echo request parameters
	// (including the client secret) in error payloads.
	if rdcloudProviderErrorCode(body) == "invalid_grant" {
		return nil, rdcloudRefreshRejected
	}
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return nil, rdcloudRefreshRejected
	}
	if resp.StatusCode != http.StatusOK {
		slog.Warn("rdcloud refresh endpoint returned error", "status", resp.StatusCode)
		return nil, rdcloudRefreshTransient
	}
	tok, err := parseRdcloudTokenResponse(body)
	if err != nil || strings.TrimSpace(tok.AccessToken) == "" {
		slog.Warn("rdcloud refresh response malformed")
		return nil, rdcloudRefreshTransient
	}
	return tok, rdcloudRefreshOK
}

// notifyRdcloudAuthExpired tells the user, in every workspace they belong to,
// that their srdcloud lineage died. Best effort: the expired mark stands even
// if a notice fails, and the dashboard banner shows the same state.
func (h *Handler) notifyRdcloudAuthExpired(ctx context.Context, userID pgtype.UUID) {
	if h.Queries == nil {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	workspaces, err := h.Queries.ListWorkspaces(ctx, userID)
	if err != nil {
		slog.Warn("rdcloud expired notice: workspace list failed", "user_id", uuidToString(userID), "error", err)
		return
	}
	details, _ := json.Marshal(map[string]string{"reason": "refresh_rejected"})
	for _, ws := range workspaces {
		_, _, err := inbox.Deliver(ctx, h.Queries, h.Bus, inbox.Notification{Params: db.CreateInboxItemParams{
			ID:            dbid.NewV7(),
			WorkspaceID:   ws.ID,
			RecipientType: "member",
			RecipientID:   userID,
			Type:          inboxTypeRdcloudAuthExpired,
			Severity:      "action_required",
			IssueID:       pgtype.UUID{},
			Title:         "srdcloud sign-in expired",
			Body: pgtype.Text{String: "Multica could not refresh your srdcloud token. Sign in with srdcloud again to restore codefree-o and project-management access.", Valid: true},
			ActorType: pgtype.Text{String: "system", Valid: true},
			Details:   details,
		}})
		if err != nil {
			slog.Warn("rdcloud expired notice failed",
				"user_id", uuidToString(userID),
				"workspace_id", uuidToString(ws.ID),
				"error", err)
		}
	}
}