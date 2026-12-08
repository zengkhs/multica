package handler

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/multica-ai/multica/server/internal/testutil"
	"github.com/multica-ai/multica/server/internal/util/secretbox"
)

// runtimeHostTable reports whether migration 783 has been applied, so host
// tests skip on an older schema instead of failing spuriously.
func runtimeHostTable(t *testing.T) bool {
	t.Helper()
	var exists bool
	if err := testPool.QueryRow(context.Background(), `
		SELECT EXISTS (
			SELECT 1 FROM information_schema.tables WHERE table_name = 'runtime_host'
		)`).Scan(&exists); err != nil {
		t.Fatalf("probe runtime_host: %v", err)
	}
	return exists
}

func requireRuntimeHostSchema(t *testing.T) {
	t.Helper()
	if testHandler == nil || testPool == nil {
		t.Skip("database not available")
	}
	if !rdcloudIdentityTable(t) || !rdcloudLifecycleColumns(t) || !runtimeHostTable(t) {
		t.Skip("migrations 781/782/783 not applied")
	}
}

// fakeHostDriver records provisioning calls and simulates container state.
type fakeHostDriver struct {
	ensureCalls []RuntimeHostContainerSpec
	running     map[string]bool
	ensureErr   error
	runningErr  error
}

func (f *fakeHostDriver) EnsureContainer(_ context.Context, spec RuntimeHostContainerSpec) error {
	if f.ensureErr != nil {
		return f.ensureErr
	}
	f.ensureCalls = append(f.ensureCalls, spec)
	if f.running == nil {
		f.running = map[string]bool{}
	}
	f.running[spec.Name] = true
	return nil
}

func (f *fakeHostDriver) ContainerRunning(_ context.Context, name string) (bool, error) {
	if f.runningErr != nil {
		return false, f.runningErr
	}
	return f.running[name], nil
}

func (f *fakeHostDriver) RemoveContainer(_ context.Context, name string) error {
	delete(f.running, name)
	return nil
}

func bootstrapEnvValue(spec RuntimeHostContainerSpec, key string) string {
	prefix := key + "="
	for _, kv := range spec.Env {
		if strings.HasPrefix(kv, prefix) {
			return strings.TrimPrefix(kv, prefix)
		}
	}
	return ""
}

// seedRuntimeHostUser binds a fresh user to srdcloud (active, fresh tokens)
// and gives them a workspace. Returns (userID, workspaceID).
func seedRuntimeHostUser(t *testing.T, box *secretbox.Box, email, subject string) (string, string) {
	t.Helper()
	userID := seedRdcloudIdentity(t, box, email, subject,
		"access-"+subject, "refresh-"+subject,
		time.Now().Add(25*time.Minute).UTC(), time.Now().UTC())
	wsID := dbfx.Workspace(t, "Runtime Host WS", "rh-"+userID[:8])
	dbfx.Member(t, wsID, userID, "owner")
	return userID, wsID
}

func insertProvisioningHost(t *testing.T, userID, wsID, secret string, expires any) string {
	t.Helper()
	var hostID string
	if err := testPool.QueryRow(context.Background(), `
		INSERT INTO runtime_host (user_id, workspace_id, host_ref, status, bootstrap_secret_hash, bootstrap_expires_at)
		VALUES ($1, $2, 'multica-host-test', 'provisioning', $3, $4)
		RETURNING id`,
		parseUUID(userID), parseUUID(wsID), hashRuntimeHostSecret(secret), expires).Scan(&hostID); err != nil {
		t.Fatalf("seed runtime_host: %v", err)
	}
	t.Cleanup(func() {
		_, _ = testPool.Exec(context.Background(), `DELETE FROM runtime_host WHERE id = $1`, parseUUID(hostID))
		_, _ = testPool.Exec(context.Background(), `DELETE FROM personal_access_token WHERE user_id = $1`, parseUUID(userID))
	})
	return hostID
}

func newRuntimeHostTestHandler(box *secretbox.Box) *Handler {
	h := newTestHandler(Config{})
	h.DB = testPool
	h.TxStarter = testPool
	h.Queries = testHandler.Queries
	h.RdcloudSecretBox = box
	h.RuntimeHosts = &RuntimeHostProvisioner{} // gateway disabled
	return h
}

func TestRuntimeHostBootstrapExchangeAndReplay(t *testing.T) {
	requireRuntimeHostSchema(t)
	box := rdcloudTestBox(t)
	userID, wsID := seedRuntimeHostUser(t, box, "rh-bootstrap@example.com", "rh-sub-bootstrap")
	h := newRuntimeHostTestHandler(box)

	secret := "test-secret-" + userID[:8]
	hostID := insertProvisioningHost(t, userID, wsID, secret, time.Now().Add(5*time.Minute).UTC())

	var got runtimeHostBootstrapResponse
	req := testutil.JSONRequest(http.MethodPost, "/api/runtime-hosts/bootstrap", map[string]string{"secret": secret})
	testutil.Call(t, h.BootstrapRuntimeHost, req).Want(http.StatusOK).JSON(&got)
	if !strings.HasPrefix(got.Token, "mul_") {
		t.Fatalf("bootstrap token = %q, want mul_ prefix", got.Token)
	}
	if got.WorkspaceID != wsID {
		t.Fatalf("bootstrap workspace = %s, want %s", got.WorkspaceID, wsID)
	}
	if got.Gateway != nil {
		t.Fatalf("gateway config present although gateway is disabled: %+v", got.Gateway)
	}

	// The row is consumed: active, hash cleared, PAT linked to the user.
	var status string
	var hash pgtype.Text
	var patID pgtype.UUID
	if err := testPool.QueryRow(context.Background(), `
		SELECT status, bootstrap_secret_hash, pat_id FROM runtime_host WHERE id = $1`,
		parseUUID(hostID)).Scan(&status, &hash, &patID); err != nil {
		t.Fatalf("read consumed host: %v", err)
	}
	if status != runtimeHostStatusActive || hash.Valid || !patID.Valid {
		t.Fatalf("consumed host = status:%s hash:%v pat:%v, want active/null/set", status, hash.Valid, patID.Valid)
	}
	var patUser string
	if err := testPool.QueryRow(context.Background(), `
		SELECT user_id FROM personal_access_token WHERE id = $1`, patID).Scan(&patUser); err != nil {
		t.Fatalf("read host PAT: %v", err)
	}
	if patUser != userID {
		t.Fatalf("host PAT owner = %s, want %s", patUser, userID)
	}

	// Replay of the consumed secret and an unknown secret both get 403.
	replay := testutil.JSONRequest(http.MethodPost, "/api/runtime-hosts/bootstrap", map[string]string{"secret": secret})
	testutil.Call(t, h.BootstrapRuntimeHost, replay).Want(http.StatusForbidden)
	unknown := testutil.JSONRequest(http.MethodPost, "/api/runtime-hosts/bootstrap", map[string]string{"secret": "no-such-secret"})
	testutil.Call(t, h.BootstrapRuntimeHost, unknown).Want(http.StatusForbidden)
}

func TestRuntimeHostBootstrapRejectsExpiredSecretAndDeadBinding(t *testing.T) {
	requireRuntimeHostSchema(t)
	box := rdcloudTestBox(t)

	// Expired exchange window.
	userID, wsID := seedRuntimeHostUser(t, box, "rh-expired@example.com", "rh-sub-expired")
	h := newRuntimeHostTestHandler(box)
	insertProvisioningHost(t, userID, wsID, "expired-secret", time.Now().Add(-1*time.Minute).UTC())
	req := testutil.JSONRequest(http.MethodPost, "/api/runtime-hosts/bootstrap", map[string]string{"secret": "expired-secret"})
	testutil.Call(t, h.BootstrapRuntimeHost, req).Want(http.StatusForbidden)

	// Valid secret but the srdcloud lineage died: no credentials are handed out.
	userID2, wsID2 := seedRuntimeHostUser(t, box, "rh-dead@example.com", "rh-sub-dead")
	insertProvisioningHost(t, userID2, wsID2, "dead-binding-secret", time.Now().Add(5*time.Minute).UTC())
	if _, err := testPool.Exec(context.Background(), `
		UPDATE rdcloud_identity SET status = 'expired' WHERE user_id = $1`, parseUUID(userID2)); err != nil {
		t.Fatalf("expire identity: %v", err)
	}
	req2 := testutil.JSONRequest(http.MethodPost, "/api/runtime-hosts/bootstrap", map[string]string{"secret": "dead-binding-secret"})
	testutil.Call(t, h.BootstrapRuntimeHost, req2).Want(http.StatusConflict)
}

func TestInternalRdcloudCredentialGates(t *testing.T) {
	h := newTestHandler(Config{})
	userID := "00000000-0000-0000-0000-000000000001"

	// Feature off (no shared secret configured): indistinguishable from absent.
	t.Setenv("MULTICA_GATEWAY_SHARED_SECRET", "")
	req := httptest.NewRequest(http.MethodGet, "/api/internal/rdcloud-credential?user_id="+userID, nil)
	testutil.Call(t, h.GetInternalRdcloudCredential, req).Want(http.StatusNotFound)

	t.Setenv("MULTICA_GATEWAY_SHARED_SECRET", "shared-test-secret")
	wrong := httptest.NewRequest(http.MethodGet, "/api/internal/rdcloud-credential?user_id="+userID, nil)
	wrong.Header.Set("X-Internal-Secret", "not-the-secret")
	testutil.Call(t, h.GetInternalRdcloudCredential, wrong).Want(http.StatusForbidden)

	badID := httptest.NewRequest(http.MethodGet, "/api/internal/rdcloud-credential?user_id=not-a-uuid", nil)
	badID.Header.Set("X-Internal-Secret", "shared-test-secret")
	testutil.Call(t, h.GetInternalRdcloudCredential, badID).Want(http.StatusBadRequest)
}

func TestInternalRdcloudCredentialIssued(t *testing.T) {
	requireRuntimeHostSchema(t)
	setRdcloudRefreshTestEnv(t)
	t.Setenv("MULTICA_GATEWAY_SHARED_SECRET", "shared-test-secret")
	box := rdcloudTestBox(t)
	userID := seedRdcloudIdentity(t, box, "rh-cred@example.com", "rh-sub-cred",
		"cred-access-token", "cred-refresh-token",
		time.Now().Add(25*time.Minute).UTC(), time.Now().UTC())

	h := newTestHandler(Config{})
	h.DB = testPool
	h.TxStarter = testPool
	h.RdcloudSecretBox = box

	req := httptest.NewRequest(http.MethodGet, "/api/internal/rdcloud-credential?user_id="+userID, nil)
	req.Header.Set("X-Internal-Secret", "shared-test-secret")
	var got map[string]string
	testutil.Call(t, h.GetInternalRdcloudCredential, req).Want(http.StatusOK).JSON(&got)
	if got["access_token"] != "cred-access-token" {
		t.Fatalf("access_token mismatch (value redacted in logs): got length %d", len(got["access_token"]))
	}
	if got["rdcloud_user_id"] != "rh-sub-cred" {
		t.Fatalf("rdcloud_user_id = %s, want rh-sub-cred", got["rdcloud_user_id"])
	}
	if got["provider_base_url"] != "https://srdcloud.example.com" {
		t.Fatalf("provider_base_url = %s, want https://srdcloud.example.com", got["provider_base_url"])
	}
	if got["client_id"] != "test-client" {
		t.Fatalf("client_id = %s, want test-client", got["client_id"])
	}
	if got["expires_at"] == "" {
		t.Fatal("expires_at empty for a token with a known expiry")
	}

	// A dead lineage serves nothing.
	if _, err := testPool.Exec(context.Background(), `
		UPDATE rdcloud_identity SET status = 'expired', access_token_enc = NULL WHERE user_id = $1`,
		parseUUID(userID)); err != nil {
		t.Fatalf("expire identity: %v", err)
	}
	req2 := httptest.NewRequest(http.MethodGet, "/api/internal/rdcloud-credential?user_id="+userID, nil)
	req2.Header.Set("X-Internal-Secret", "shared-test-secret")
	testutil.Call(t, h.GetInternalRdcloudCredential, req2).Want(http.StatusConflict)
}

func TestRuntimeHostProvisionerLifecycle(t *testing.T) {
	requireRuntimeHostSchema(t)
	userID := dbfx.User(t, "RH Provision User", "rh-prov@example.com")
	wsID := dbfx.Workspace(t, "RH Prov WS", "rh-"+userID[:8])
	dbfx.Member(t, wsID, userID, "owner")
	t.Cleanup(func() {
		_, _ = testPool.Exec(context.Background(), `DELETE FROM runtime_host WHERE user_id = $1`, parseUUID(userID))
	})

	fake := &fakeHostDriver{}
	p := &RuntimeHostProvisioner{
		DB:        testPool,
		Queries:   testHandler.Queries,
		Driver:    fake,
		Image:     "rh-test-image",
		Network:   "rh-test-net",
		ServerURL: "http://multica-server:8080",
		Model:     "test-model",
	}
	ctx := context.Background()
	uid, wid := parseUUID(userID), parseUUID(wsID)
	name := "multica-host-" + userID[:8] + "-" + wsID[:8]

	// First pass provisions and stores the hashed secret.
	if err := p.EnsureHostsForUser(ctx, uid); err != nil {
		t.Fatalf("first ensure: %v", err)
	}
	if len(fake.ensureCalls) != 1 {
		t.Fatalf("ensure calls = %d, want 1", len(fake.ensureCalls))
	}
	spec := fake.ensureCalls[0]
	if spec.Name != name || spec.Image != "rh-test-image" || spec.Network != "rh-test-net" {
		t.Fatalf("unexpected spec: %+v", spec)
	}
	secret := bootstrapEnvValue(spec, "MULTICA_BOOTSTRAP_SECRET")
	if secret == "" {
		t.Fatal("bootstrap secret missing from container env")
	}
	if bootstrapEnvValue(spec, "MULTICA_SERVER_URL") != "http://multica-server:8080" {
		t.Fatal("server url missing from container env")
	}
	if spec.Labels["multica.user-id"] != userID || spec.Labels["multica.workspace-id"] != wsID {
		t.Fatalf("ownership labels wrong: %+v", spec.Labels)
	}
	var hash string
	if err := testPool.QueryRow(ctx, `
		SELECT bootstrap_secret_hash FROM runtime_host WHERE user_id = $1 AND workspace_id = $2`,
		uid, wid).Scan(&hash); err != nil {
		t.Fatalf("read host row: %v", err)
	}
	if hash != hashRuntimeHostSecret(secret) {
		t.Fatal("stored hash does not match the issued secret")
	}

	// An open exchange window is not re-provisioned.
	if err := p.EnsureHostsForUser(ctx, uid); err != nil {
		t.Fatalf("second ensure: %v", err)
	}
	if len(fake.ensureCalls) != 1 {
		t.Fatalf("ensure calls = %d after open-window pass, want 1", len(fake.ensureCalls))
	}

	// Consumed + running: healthy, untouched.
	if _, err := testPool.Exec(ctx, `
		UPDATE runtime_host SET status = 'active', bootstrap_secret_hash = NULL
		WHERE user_id = $1 AND workspace_id = $2`, uid, wid); err != nil {
		t.Fatalf("consume host: %v", err)
	}
	if err := p.EnsureHostsForUser(ctx, uid); err != nil {
		t.Fatalf("healthy ensure: %v", err)
	}
	if len(fake.ensureCalls) != 1 {
		t.Fatalf("ensure calls = %d for a running host, want 1", len(fake.ensureCalls))
	}

	// Confirmed dead: re-provisioned with a NEW secret.
	fake.running[name] = false
	if err := p.EnsureHostsForUser(ctx, uid); err != nil {
		t.Fatalf("recovery ensure: %v", err)
	}
	if len(fake.ensureCalls) != 2 {
		t.Fatalf("ensure calls = %d after recovery, want 2", len(fake.ensureCalls))
	}
	if newSecret := bootstrapEnvValue(fake.ensureCalls[1], "MULTICA_BOOTSTRAP_SECRET"); newSecret == "" || newSecret == secret {
		t.Fatal("recovery must issue a fresh bootstrap secret")
	}

	// Engine failure marks the row failed with a retry clock; the backoff is
	// respected, and a user-initiated force rebuild overrides it.
	if _, err := testPool.Exec(ctx, `
		UPDATE runtime_host SET bootstrap_expires_at = now() - interval '1 minute'
		WHERE user_id = $1 AND workspace_id = $2`, uid, wid); err != nil {
		t.Fatalf("expire window: %v", err)
	}
	fake.ensureErr = errors.New("engine down")
	if err := p.EnsureHostsForUser(ctx, uid); err == nil {
		t.Fatal("expected provisioning error when the engine fails")
	}
	var status string
	var next pgtype.Timestamptz
	if err := testPool.QueryRow(ctx, `
		SELECT status, next_attempt_at FROM runtime_host WHERE user_id = $1 AND workspace_id = $2`,
		uid, wid).Scan(&status, &next); err != nil {
		t.Fatalf("read failed host: %v", err)
	}
	if status != runtimeHostStatusFailed || !next.Valid || !next.Time.After(time.Now()) {
		t.Fatalf("failed host = status:%s next:%v, want failed with a future retry clock", status, next)
	}
	fake.ensureErr = nil
	if err := p.EnsureHostsForUser(ctx, uid); err != nil {
		t.Fatalf("backoff ensure: %v", err)
	}
	if len(fake.ensureCalls) != 2 {
		t.Fatalf("ensure calls = %d during backoff, want 2", len(fake.ensureCalls))
	}
	if err := p.ensureHost(ctx, uid, wid, true); err != nil {
		t.Fatalf("force rebuild: %v", err)
	}
	if len(fake.ensureCalls) != 3 {
		t.Fatalf("ensure calls = %d after force rebuild, want 3", len(fake.ensureCalls))
	}
}

func TestGetMyRuntimeHost(t *testing.T) {
	h := newTestHandler(Config{})
	req := httptest.NewRequest(http.MethodGet, "/api/rdcloud/runtime-host", nil)
	testutil.Call(t, h.GetMyRuntimeHost, req).Want(http.StatusUnauthorized)

	requireRuntimeHostSchema(t)
	box := rdcloudTestBox(t)
	userID, wsID := seedRuntimeHostUser(t, box, "rh-status@example.com", "rh-sub-status")
	insertProvisioningHost(t, userID, wsID, "status-secret", time.Now().Add(5*time.Minute).UTC())

	h = newRuntimeHostTestHandler(box)
	authed := httptest.NewRequest(http.MethodGet, "/api/rdcloud/runtime-host", nil)
	authed.Header.Set("X-User-ID", userID)
	var got map[string]any
	testutil.Call(t, h.GetMyRuntimeHost, authed).Want(http.StatusOK).JSON(&got)
	if got["enabled"] != true || got["provisioned"] != true || got["status"] != runtimeHostStatusProvisioning {
		t.Fatalf("host status = %+v, want enabled/provisioned/provisioning", got)
	}

	// Feature off: enabled=false, no row lookup.
	h.RuntimeHosts = nil
	off := httptest.NewRequest(http.MethodGet, "/api/rdcloud/runtime-host", nil)
	off.Header.Set("X-User-ID", userID)
	var gotOff map[string]any
	testutil.Call(t, h.GetMyRuntimeHost, off).Want(http.StatusOK).JSON(&gotOff)
	if gotOff["enabled"] != false {
		t.Fatalf("disabled host status = %+v, want enabled=false", gotOff)
	}
}