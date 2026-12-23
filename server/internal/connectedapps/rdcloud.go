package connectedapps

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/jackc/pgx/v5/pgtype"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/internal/util"
)

// 研发云 (srdcloud) MCP app provisioned from SSO login rather than from an
// OAuth connect link. The user already holds a 研发云 token bound in
// rdcloud_identity (kept alive by handler.RunRdcloudTokenRefresher), so
// connectedapps only stores an identity-backed connection row and reads the
// current token from that single authority at call time. Tokens are never
// duplicated into remote_app_connection for this app.
const (
	RdcloudSlug = "rdcloud"
	// Sentinel redirect URI marking an oauth_client row as SSO-provisioned
	// instead of a dynamically registered OAuth client.
	RdcloudClientRedirectURI = "sso-provisioned"
)

// ErrRdcloudSSOManaged means 研发云 connects through SSO identity, not an
// OAuth connect link, so a manual connect handshake is not available.
var ErrRdcloudSSOManaged = errors.New("connectedapps: rdcloud is provisioned from SSO login")

// RdcloudIdentityToken resolves the current 研发云 access token for a bound
// user (personal scope), or the service account token (team scope, userID
// invalid). Returning an empty string means the identity is no longer usable.
type RdcloudIdentityToken func(ctx context.Context, userID pgtype.UUID) (string, error)

// ProvisionRdcloudConnection ensures an identity-backed remote_app_connection
// exists for the given owner and scope, so the app appears in the catalog and
// agents can choose team or personal account. Safe to call on every login.
func (s *Service) ProvisionRdcloudConnection(ctx context.Context, workspaceID, ownerID, actorID pgtype.UUID, scope string) (db.RemoteAppConnection, error) {
	if s.remote == nil {
		return db.RemoteAppConnection{}, ErrAccountMissing
	}
	if _, ok := s.RemoteApp(RdcloudSlug); !ok {
		return db.RemoteAppConnection{}, fmt.Errorf("connectedapps: %s app is not configured", RdcloudSlug)
	}
	if !ValidScope(scope) {
		return db.RemoteAppConnection{}, fmt.Errorf("connectedapps: invalid scope %q", scope)
	}
	client, err := s.rdcloudOAuthClient(ctx)
	if err != nil {
		return db.RemoteAppConnection{}, err
	}
	row, err := s.q.UpsertRemoteAppConnection(ctx, db.UpsertRemoteAppConnectionParams{
		AppSlug:       RdcloudSlug,
		Scope:         scope,
		OwnerID:       ownerID,
		ConnectedBy:   actorID,
		OauthClientID: client.ID,
		WorkspaceID:   workspaceID,
	})
	if err != nil {
		return row, fmt.Errorf("connectedapps: provision %s account: %w", RdcloudSlug, err)
	}
	s.dropRemoteTools(row.ID)
	slog.InfoContext(ctx, "connectedapps: provisioned rdcloud account",
		"connection_id", util.UUIDToString(row.ID), "scope", scope)
	return row, nil
}

// rdcloudOAuthClient returns the sentinel client row referenced by SSO-
// provisioned connections. It carries no OAuth endpoints or secret.
func (s *Service) rdcloudOAuthClient(ctx context.Context) (db.RemoteAppOauthClient, error) {
	key := db.GetRemoteAppOAuthClientParams{AppSlug: RdcloudSlug, RedirectUri: RdcloudClientRedirectURI}
	row, err := s.q.GetRemoteAppOAuthClient(ctx, key)
	if err == nil {
		return row, nil
	}
	if !isNoRows(err) {
		return row, err
	}
	row, err = s.q.InsertRemoteAppOAuthClient(ctx, db.InsertRemoteAppOAuthClientParams{
		AppSlug:                 RdcloudSlug,
		RedirectUri:             RdcloudClientRedirectURI,
		AuthorizationEndpoint:   "",
		TokenEndpoint:           "",
		Scope:                   "",
		ClientID:                RdcloudClientRedirectURI,
		ClientSecret:            nil,
		TokenEndpointAuthMethod: "none",
	})
	if isNoRows(err) {
		return s.q.GetRemoteAppOAuthClient(ctx, key)
	}
	return row, err
}

// rdcloudToken returns the live token from rdcloud_identity for an
// identity-backed connection. Errors are logged and collapsed to
// ErrAccountMissing so the gateway prompts a re-login rather than leaking the
// underlying provider error.
func (s *Service) rdcloudToken(ctx context.Context, row db.RemoteAppConnection) (string, error) {
	if s.remote == nil || s.remote.rdcloudIdentityToken == nil {
		return "", ErrAccountMissing
	}
	owner := row.OwnerID
	if row.Scope == ScopeTeam {
		owner = pgtype.UUID{}
	}
	token, err := s.remote.rdcloudIdentityToken(ctx, owner)
	if err != nil || strings.TrimSpace(token) == "" {
		slog.InfoContext(ctx, "connectedapps: rdcloud identity token unavailable",
			"connection_id", util.UUIDToString(row.ID), "scope", row.Scope, "error", err)
		return "", ErrAccountMissing
	}
	return token, nil
}

// isRdcloudProvisioned reports whether client marks an SSO-provisioned app.
func isRdcloudProvisioned(client db.RemoteAppOauthClient) bool {
	return client.AppSlug == RdcloudSlug && client.RedirectUri == RdcloudClientRedirectURI
}
