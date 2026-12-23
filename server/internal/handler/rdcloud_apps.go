package handler

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/connectedapps"
	"github.com/multica-ai/multica/server/internal/util"
)

// 研发云 MCP app provisioning from the existing SSO identity binding.
//
// rdcloud_identity is the single refresh authority for 研发云 tokens
// (rdcloud_session.go). Instead of copying tokens into remote_app_connection,
// connectedapps stores identity-backed connection rows and asks
// RdcloudIdentityAccessToken for the live token on every MCP call. That keeps
// the vendor's single-use refresh-token lineage intact and guarantees agents
// always act with the token the central refresher last issued.
//
// Configuration:
//   RDCLOUD_MCP_URL             enables the 研发云 RemoteApp (required)
//   RDCLOUD_TEAM_ACCESS_TOKEN   service-account token used for team scope
//                               (optional; without it only personal works)

// RdcloudIdentityAccessToken is the connectedapps.RdcloudIdentityToken hook.
// Personal scope resolves the caller's rdcloud_identity row; team scope uses
// the operator-configured service-account token.
func (h *Handler) RdcloudIdentityAccessToken(ctx context.Context, userID pgtype.UUID) (string, error) {
	if !userID.Valid {
		return strings.TrimSpace(os.Getenv("RDCLOUD_TEAM_ACCESS_TOKEN")), nil
	}
	if h.DB == nil || h.RdcloudSecretBox == nil {
		return "", nil
	}
	var status string
	var enc []byte
	err := h.DB.QueryRow(ctx,
		`SELECT status, access_token_enc FROM rdcloud_identity WHERE user_id = $1`,
		userID).Scan(&status, &enc)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if status != rdcloudIdentityActive || len(enc) == 0 {
		return "", nil
	}
	plain, err := h.RdcloudSecretBox.Open(enc)
	if err != nil {
		return "", err
	}
	return string(plain), nil
}

// provisionRdcloudPersonalApps ensures the just-authenticated user has an
// identity-backed personal connection in every workspace they belong to, so
// they never have to click "OAuth 登录" for 研发云. Best effort: a failure
// must not lock the user out of the session they just established.
func (h *Handler) provisionRdcloudPersonalApps(ctx context.Context, userID pgtype.UUID) {
	if h.ConnectedApps == nil || h.Queries == nil || !userID.Valid {
		return
	}
	workspaces, err := h.Queries.ListWorkspaces(ctx, userID)
	if err != nil {
		slog.WarnContext(ctx, "rdcloud personal app provisioning: list workspaces failed",
			"user_id", util.UUIDToString(userID), "error", err)
		return
	}
	for _, ws := range workspaces {
		if _, err := h.ConnectedApps.ProvisionRdcloudConnection(
			ctx, ws.ID, userID, userID, connectedapps.ScopePersonal,
		); err != nil {
			slog.WarnContext(ctx, "rdcloud personal app provisioning failed",
				"user_id", util.UUIDToString(userID), "workspace_id", util.UUIDToString(ws.ID), "error", err)
		}
	}
}

// ProvisionRdcloudTeamApp (POST /api/apps/rdcloud/team/provision) creates the
// workspace-wide team connection for 研发云. Admin only; requires
// RDCLOUD_TEAM_ACCESS_TOKEN so the team identity is a service account rather
// than any individual admin's personal login.
func (h *Handler) ProvisionRdcloudTeamApp(w http.ResponseWriter, r *http.Request) {
	member, workspaceID, isAdmin, ok := h.appsMember(w, r)
	if !ok {
		return
	}
	if !isAdmin {
		writeError(w, http.StatusForbidden, "only workspace admins can provision the team account")
		return
	}
	if strings.TrimSpace(os.Getenv("RDCLOUD_TEAM_ACCESS_TOKEN")) == "" {
		writeError(w, http.StatusBadRequest, "RDCLOUD_TEAM_ACCESS_TOKEN is not configured")
		return
	}
	if h.ConnectedApps == nil {
		writeError(w, http.StatusServiceUnavailable, "connected apps are not available")
		return
	}
	if _, ok := h.ConnectedApps.RemoteApp(connectedapps.RdcloudSlug); !ok {
		writeFeatureDisabled(w, "apps_not_configured", "研发云 MCP app is not configured on this server")
		return
	}
	row, err := h.ConnectedApps.ProvisionRdcloudConnection(
		r.Context(), workspaceID, workspaceID, member.UserID, connectedapps.ScopeTeam,
	)
	if err != nil {
		slog.WarnContext(r.Context(), "rdcloud team app provisioning failed", "error", err)
		writeError(w, http.StatusBadGateway, "failed to provision 研发云 team account")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"connection_id": util.UUIDToString(row.ID),
		"toolkit_slug":  row.AppSlug,
		"scope":         row.Scope,
	})
}
