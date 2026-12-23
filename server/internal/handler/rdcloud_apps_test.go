package handler

import (
	"bytes"
	"context"
	"errors"
	"testing"

	"github.com/multica-ai/multica/server/internal/connectedapps"
	"github.com/multica-ai/multica/server/internal/util/secretbox"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// TestRdcloudProvisionedConnections covers the SSO-provisioned 研发云 MCP app:
// both personal and team connections are identity-backed (no duplicated
// tokens), and RdcloudIdentityAccessToken reads the live token from
// rdcloud_identity.
func TestRdcloudProvisionedConnections(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	box, err := secretbox.New(bytes.Repeat([]byte{7}, secretbox.KeySize))
	if err != nil {
		t.Fatal(err)
	}
	f := newAppsFixture(t, func(cfg *connectedapps.Config) {
		cfg.SecretBox, cfg.DB = box, testPool
		cfg.RemoteApps = []connectedapps.RemoteApp{
			{Slug: connectedapps.RdcloudSlug, Name: "研发云", Endpoint: "https://rdcloud.test/mcp", Category: "developer tools"},
		}
		cfg.RdcloudIdentityToken = testHandler.RdcloudIdentityAccessToken
	})
	ctx := context.Background()
	owner, ws := parseUUID(testUserID), parseUUID(testWorkspaceID)
	t.Cleanup(func() {
		_, _ = testPool.Exec(ctx, `DELETE FROM remote_app_connection WHERE app_slug = $1`, connectedapps.RdcloudSlug)
		_, _ = testPool.Exec(ctx, `DELETE FROM remote_app_oauth_client WHERE app_slug = $1`, connectedapps.RdcloudSlug)
		_, _ = testPool.Exec(ctx, `DELETE FROM rdcloud_identity WHERE user_id = $1`, owner)
	})

	for _, scope := range []string{connectedapps.ScopePersonal, connectedapps.ScopeTeam} {
		target := owner
		if scope == connectedapps.ScopeTeam {
			target = ws
		}
		row, err := f.h.ConnectedApps.ProvisionRdcloudConnection(ctx, ws, target, owner, scope)
		if err != nil {
			t.Fatalf("provision %s: %v", scope, err)
		}
		if row.AccessToken != nil || row.RefreshToken != nil {
			t.Fatalf("%s connection must not duplicate provider tokens", scope)
		}
		active, err := f.h.Queries.GetActiveRemoteAppConnection(ctx, db.GetActiveRemoteAppConnectionParams{
			AppSlug: connectedapps.RdcloudSlug, Scope: scope, OwnerID: target, WorkspaceID: ws,
		})
		if err != nil || active.ID != row.ID {
			t.Fatalf("active %s connection missing: %v", scope, err)
		}
		// Provisioning is idempotent across repeated logins.
		again, err := f.h.ConnectedApps.ProvisionRdcloudConnection(ctx, ws, target, owner, scope)
		if err != nil || again.ID != row.ID {
			t.Fatalf("provisioning must be idempotent: %v", err)
		}
	}
	if _, ok := f.h.ConnectedApps.RemoteApp(connectedapps.RdcloudSlug); !ok {
		t.Fatal("rdcloud remote app not registered")
	}

	sealed, err := box.Seal([]byte("live-rdcloud-token"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := testPool.Exec(ctx, `
		INSERT INTO rdcloud_identity (user_id, rdcloud_user_id, email, access_token_enc, status)
		VALUES ($1, 'rdcloud-sub-test', 'rdcloud@example.test', $2, 'active')
		ON CONFLICT (user_id) DO UPDATE SET access_token_enc = EXCLUDED.access_token_enc, status = 'active'`,
		owner, sealed); err != nil {
		t.Fatal(err)
	}
	f.h.RdcloudSecretBox = box
	token, err := f.h.RdcloudIdentityAccessToken(ctx, owner)
	if err != nil || token != "live-rdcloud-token" {
		t.Fatalf("personal identity token: got %q, err %v", token, err)
	}
	if _, err := f.h.ConnectedApps.BeginRemoteConnect(ctx, connectedapps.RdcloudSlug, connectedapps.ScopePersonal, ws, owner, owner, "", false); !errors.Is(err, connectedapps.ErrRdcloudSSOManaged) {
		t.Fatalf("BeginRemoteConnect(rdcloud) = %v, want ErrRdcloudSSOManaged", err)
	}
}
