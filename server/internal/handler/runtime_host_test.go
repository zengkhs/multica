package handler

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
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
	removeCalls []string
	running     map[string]bool
	ensureErr   error
	runningErr  error
	removeErr   error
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
	f.removeCalls = append(f.removeCalls, name)
	if f.removeErr != nil {
		return f.removeErr
	}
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

func TestRuntimeHostBootstrapResetsCliConfigAppliedVersion(t *testing.T) {
	requireRuntimeHostSchema(t)
	requireOpencodeConfigSchema(t)
	box := rdcloudTestBox(t)
	userID, wsID := seedRuntimeHostUser(t, box, "rh-cli-reset@example.com", "rh-sub-cli-reset")
	h := newRuntimeHostTestHandler(box)

	if _, err := testPool.Exec(context.Background(), `
		INSERT INTO runtime_host_cli_config (user_id, cli, models, mcps, version, applied_version, applied_at, last_error, updated_at)
		VALUES ($1, 'opencode', ARRAY['GLM-5.3-TokenPlan'], ARRAY[]::text[], 4, 4, now(), 'stale error', now())`,
		parseUUID(userID)); err != nil {
		t.Fatalf("seed cli config: %v", err)
	}
	t.Cleanup(func() {
		_, _ = testPool.Exec(context.Background(), `DELETE FROM runtime_host_cli_config WHERE user_id = $1`, parseUUID(userID))
	})

	secret := "test-secret-" + userID[:8]
	insertProvisioningHost(t, userID, wsID, secret, time.Now().Add(5*time.Minute).UTC())
	req := testutil.JSONRequest(http.MethodPost, "/api/runtime-hosts/bootstrap", map[string]string{"secret": secret})
	testutil.Call(t, h.BootstrapRuntimeHost, req).Want(http.StatusOK)

	var version, appliedVersion int64
	var appliedAt pgtype.Timestamptz
	var lastError string
	if err := testPool.QueryRow(context.Background(), `
		SELECT version, applied_version, applied_at, last_error
		FROM runtime_host_cli_config WHERE user_id = $1 AND cli = 'opencode'`,
		parseUUID(userID)).Scan(&version, &appliedVersion, &appliedAt, &lastError); err != nil {
		t.Fatalf("read cli config: %v", err)
	}
	if version != 4 || appliedVersion != 0 || appliedAt.Valid || lastError != "" {
		t.Fatalf("cli config after bootstrap = version:%d applied:%d applied_at:%v error:%q, want 4/0/null/empty",
			version, appliedVersion, appliedAt.Valid, lastError)
	}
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
	if err := p.ensureHost(ctx, uid, wid, true, true); err != nil {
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

// ---------------------------------------------------------------------------
// Idle reclamation (migration 785).
// ---------------------------------------------------------------------------

// runtimeHostIdleColumn reports whether migration 785 has been applied, so the
// reaper tests skip on an older schema instead of failing spuriously.
func runtimeHostIdleColumn(t *testing.T) bool {
	t.Helper()
	var exists bool
	if err := testPool.QueryRow(context.Background(), `
		SELECT EXISTS (
			SELECT 1 FROM information_schema.columns
			WHERE table_name = 'runtime_host' AND column_name = 'recycled_at'
		)`).Scan(&exists); err != nil {
		t.Fatalf("probe runtime_host.recycled_at: %v", err)
	}
	return exists
}

func requireRuntimeHostIdleSchema(t *testing.T) {
	t.Helper()
	requireRuntimeHostSchema(t)
	if !runtimeHostIdleColumn(t) {
		t.Skip("migration 785 not applied")
	}
}

func TestRuntimeHostIdleTTLFromEnv(t *testing.T) {
	cases := []struct {
		raw  string
		want time.Duration
	}{
		{"", runtimeHostDefaultIdleTTL},
		{"168h", 168 * time.Hour},
		{"30m", 30 * time.Minute},
		{"168", 168 * time.Hour},
		{"0.5", 30 * time.Minute},
		{"0", 0},
		{"off", 0},
		{"OFF", 0},
		{"disabled", 0},
		{" 72h ", 72 * time.Hour},
		{"-5h", runtimeHostDefaultIdleTTL},
		{"nonsense", runtimeHostDefaultIdleTTL},
	}
	for _, tc := range cases {
		if got := runtimeHostIdleTTLFromEnv(tc.raw); got != tc.want {
			t.Errorf("idleTTLFromEnv(%q) = %s, want %s", tc.raw, got, tc.want)
		}
	}
}

// insertActiveHost seeds a consumed (active) host with a live PAT. lastTaskAt
// and updatedAt accept nil for SQL NULL; a nil updatedAt falls back to now().
func insertActiveHost(t *testing.T, userID, wsID, hostRef string, lastTaskAt, updatedAt any) (string, string) {
	t.Helper()
	ctx := context.Background()
	var patID string
	if err := testPool.QueryRow(ctx, `
		INSERT INTO personal_access_token (user_id, name, token_hash, token_prefix, expires_at)
		VALUES ($1, 'runtime-host', $2, 'rh-idle-pat', now() + interval '90 days')
		RETURNING id`,
		parseUUID(userID), "rh-idle-hash-"+userID[:8]).Scan(&patID); err != nil {
		t.Fatalf("seed host PAT: %v", err)
	}
	var hostID string
	if err := testPool.QueryRow(ctx, `
		INSERT INTO runtime_host (user_id, workspace_id, host_ref, status, pat_id, last_task_at, updated_at)
		VALUES ($1, $2, $3, 'active', $4, $5, COALESCE($6::timestamptz, now()))
		RETURNING id`,
		parseUUID(userID), parseUUID(wsID), hostRef, parseUUID(patID), lastTaskAt, updatedAt).Scan(&hostID); err != nil {
		t.Fatalf("seed active host: %v", err)
	}
	t.Cleanup(func() {
		_, _ = testPool.Exec(context.Background(), `DELETE FROM runtime_host WHERE id = $1`, parseUUID(hostID))
		_, _ = testPool.Exec(context.Background(), `DELETE FROM personal_access_token WHERE id = $1`, parseUUID(patID))
	})
	return hostID, patID
}

func newIdleTestProvisioner(fake *fakeHostDriver, ttl time.Duration) *RuntimeHostProvisioner {
	return &RuntimeHostProvisioner{
		DB:      testPool,
		Queries: testHandler.Queries,
		Driver:  fake,
		Image:   "rh-idle-image",
		Network: "rh-idle-net",
		IdleTTL: ttl,
	}
}

func hostStatusOf(t *testing.T, hostID string) (string, pgtype.Text, pgtype.Timestamptz) {
	t.Helper()
	var status string
	var hostRef pgtype.Text
	var recycledAt pgtype.Timestamptz
	if err := testPool.QueryRow(context.Background(),
		`SELECT status, host_ref, recycled_at FROM runtime_host WHERE id = $1`,
		parseUUID(hostID)).Scan(&status, &hostRef, &recycledAt); err != nil {
		t.Fatalf("read host row: %v", err)
	}
	return status, hostRef, recycledAt
}

func TestRuntimeHostIdleRecycle(t *testing.T) {
	requireRuntimeHostIdleSchema(t)
	box := rdcloudTestBox(t)
	userID, wsID := seedRuntimeHostUser(t, box, "rh-idle@example.com", "rh-sub-idle")
	const name = "multica-host-idle"
	fake := &fakeHostDriver{running: map[string]bool{name: true}}
	p := newIdleTestProvisioner(fake, time.Hour)
	hostID, patID := insertActiveHost(t, userID, wsID, name, time.Now().Add(-48*time.Hour).UTC(), nil)
	ctx := context.Background()

	p.recycleIdleHosts(ctx)

	status, hostRef, recycledAt := hostStatusOf(t, hostID)
	if status != runtimeHostStatusRecycled {
		t.Fatalf("status = %s, want recycled", status)
	}
	if !recycledAt.Valid {
		t.Fatal("recycled_at must be stamped on reclamation")
	}
	if hostRef.Valid {
		t.Fatalf("host_ref = %q, want NULL after a completed teardown", hostRef.String)
	}
	if fake.running[name] {
		t.Fatal("idle container must be removed")
	}
	var revoked bool
	if err := testPool.QueryRow(ctx, `SELECT revoked FROM personal_access_token WHERE id = $1`,
		parseUUID(patID)).Scan(&revoked); err != nil {
		t.Fatalf("read PAT: %v", err)
	}
	if !revoked {
		t.Fatal("host PAT must be revoked when the container is reclaimed")
	}

	// A second pass is a no-op: nothing left to tear down.
	before := len(fake.removeCalls)
	p.recycleIdleHosts(ctx)
	if len(fake.removeCalls) != before {
		t.Fatalf("teardown re-ran on an already-finalized host (%d -> %d)", before, len(fake.removeCalls))
	}
}

func TestRuntimeHostIdleRecycleNeverUsedHost(t *testing.T) {
	requireRuntimeHostIdleSchema(t)
	box := rdcloudTestBox(t)
	userID, wsID := seedRuntimeHostUser(t, box, "rh-idle-unused@example.com", "rh-sub-idle-unused")
	const name = "multica-host-idle-unused"
	fake := &fakeHostDriver{running: map[string]bool{name: true}}
	p := newIdleTestProvisioner(fake, time.Hour)
	// last_task_at NULL: the clock falls back to the bootstrap activation time,
	// so a host that never ran a task does not live forever.
	hostID, _ := insertActiveHost(t, userID, wsID, name, nil, time.Now().Add(-48*time.Hour).UTC())

	p.recycleIdleHosts(context.Background())

	if status, _, _ := hostStatusOf(t, hostID); status != runtimeHostStatusRecycled {
		t.Fatalf("never-used host status = %s, want recycled", status)
	}
}

func TestRuntimeHostIdleRecycleRespectsFreshActivity(t *testing.T) {
	requireRuntimeHostIdleSchema(t)
	box := rdcloudTestBox(t)
	userID, wsID := seedRuntimeHostUser(t, box, "rh-idle-fresh@example.com", "rh-sub-idle-fresh")
	const name = "multica-host-idle-fresh"
	fake := &fakeHostDriver{running: map[string]bool{name: true}}
	p := newIdleTestProvisioner(fake, time.Hour)
	hostID, _ := insertActiveHost(t, userID, wsID, name, time.Now().UTC(), nil)

	p.recycleIdleHosts(context.Background())

	if status, _, _ := hostStatusOf(t, hostID); status != runtimeHostStatusActive {
		t.Fatalf("recently-active host status = %s, want active", status)
	}
	if !fake.running[name] {
		t.Fatal("a host inside the idle window must keep its container")
	}
}

func TestRuntimeHostIdleRecycleSkipsInFlight(t *testing.T) {
	requireRuntimeHostIdleSchema(t)
	box := rdcloudTestBox(t)
	userID, wsID := seedRuntimeHostUser(t, box, "rh-idle-busy@example.com", "rh-sub-idle-busy")
	const name = "multica-host-idle-busy"
	fake := &fakeHostDriver{running: map[string]bool{name: true}}
	p := newIdleTestProvisioner(fake, time.Hour)
	hostID, _ := insertActiveHost(t, userID, wsID, name, time.Now().Add(-48*time.Hour).UTC(), nil)

	// An old task clock but live work: the in-flight guard must win.
	runtimeID := dbfx.Runtime(t, "rh idle busy rt", testutil.Cols{"workspace_id": wsID, "owner_id": userID})
	agentID := dbfx.Agent(t, "rh idle busy agent", runtimeID, testutil.Cols{"workspace_id": wsID})
	dbfx.Task(t, agentID, testutil.Cols{"runtime_id": runtimeID, "status": "running"})

	p.recycleIdleHosts(context.Background())

	if status, _, _ := hostStatusOf(t, hostID); status != runtimeHostStatusActive {
		t.Fatalf("busy host status = %s, want active", status)
	}
	if !fake.running[name] {
		t.Fatal("a host with an in-flight task must never be torn down")
	}
}

func TestRuntimeHostIdleRecycleDisabled(t *testing.T) {
	requireRuntimeHostIdleSchema(t)
	box := rdcloudTestBox(t)
	userID, wsID := seedRuntimeHostUser(t, box, "rh-idle-off@example.com", "rh-sub-idle-off")
	const name = "multica-host-idle-off"
	fake := &fakeHostDriver{running: map[string]bool{name: true}}
	p := newIdleTestProvisioner(fake, 0)
	hostID, _ := insertActiveHost(t, userID, wsID, name, time.Now().Add(-48*time.Hour).UTC(), nil)

	p.recycleIdleHosts(context.Background())

	if status, _, _ := hostStatusOf(t, hostID); status != runtimeHostStatusActive {
		t.Fatalf("TTL=0 host status = %s, want active (reaper disabled)", status)
	}
	if len(fake.removeCalls) != 0 {
		t.Fatalf("TTL=0 must not touch the engine, got %d remove calls", len(fake.removeCalls))
	}
}

func TestRuntimeHostTeardownRetriesAfterEngineFailure(t *testing.T) {
	requireRuntimeHostIdleSchema(t)
	box := rdcloudTestBox(t)
	userID, wsID := seedRuntimeHostUser(t, box, "rh-idle-retry@example.com", "rh-sub-idle-retry")
	const name = "multica-host-idle-retry"
	fake := &fakeHostDriver{running: map[string]bool{name: true}, removeErr: errors.New("engine down")}
	p := newIdleTestProvisioner(fake, time.Hour)
	hostID, patID := insertActiveHost(t, userID, wsID, name, time.Now().Add(-48*time.Hour).UTC(), nil)
	ctx := context.Background()

	p.recycleIdleHosts(ctx)

	// Claimed, but the container is still there: host_ref stays set so the next
	// tick retries instead of leaking the container.
	status, hostRef, _ := hostStatusOf(t, hostID)
	if status != runtimeHostStatusRecycled || !hostRef.Valid {
		t.Fatalf("after failed teardown: status=%s host_ref=%v, want recycled with host_ref retained", status, hostRef)
	}
	var revoked bool
	if err := testPool.QueryRow(ctx, `SELECT revoked FROM personal_access_token WHERE id = $1`,
		parseUUID(patID)).Scan(&revoked); err != nil {
		t.Fatalf("read PAT: %v", err)
	}
	if revoked {
		t.Fatal("PAT must not be revoked before the container is actually gone")
	}

	fake.removeErr = nil
	p.recycleIdleHosts(ctx)

	status, hostRef, _ = hostStatusOf(t, hostID)
	if status != runtimeHostStatusRecycled || hostRef.Valid {
		t.Fatalf("after retry: status=%s host_ref=%v, want recycled with host_ref cleared", status, hostRef)
	}
	if fake.running[name] {
		t.Fatal("retry must remove the container")
	}
	if err := testPool.QueryRow(ctx, `SELECT revoked FROM personal_access_token WHERE id = $1`,
		parseUUID(patID)).Scan(&revoked); err != nil {
		t.Fatalf("read PAT after retry: %v", err)
	}
	if !revoked {
		t.Fatal("retry must revoke the host PAT")
	}
}

func TestRuntimeHostTeardownRestoresHostWhenWorkArrives(t *testing.T) {
	requireRuntimeHostIdleSchema(t)
	box := rdcloudTestBox(t)
	userID, wsID := seedRuntimeHostUser(t, box, "rh-idle-restore@example.com", "rh-sub-idle-restore")
	const name = "multica-host-idle-restore"
	fake := &fakeHostDriver{running: map[string]bool{name: true}}
	p := newIdleTestProvisioner(fake, time.Hour)
	hostID, _ := insertActiveHost(t, userID, wsID, name, time.Now().Add(-48*time.Hour).UTC(), nil)
	ctx := context.Background()

	// Claim first, then let work arrive before teardown runs.
	p.claimIdleHosts(ctx)
	if status, _, _ := hostStatusOf(t, hostID); status != runtimeHostStatusRecycled {
		t.Fatalf("claim status = %s, want recycled", status)
	}
	runtimeID := dbfx.Runtime(t, "rh idle restore rt", testutil.Cols{"workspace_id": wsID, "owner_id": userID})
	agentID := dbfx.Agent(t, "rh idle restore agent", runtimeID, testutil.Cols{"workspace_id": wsID})
	dbfx.Task(t, agentID, testutil.Cols{"runtime_id": runtimeID, "status": "queued"})

	p.teardownRecycledHosts(ctx)

	status, hostRef, recycledAt := hostStatusOf(t, hostID)
	if status != runtimeHostStatusActive {
		t.Fatalf("status = %s, want active (host handed back)", status)
	}
	if !hostRef.Valid || recycledAt.Valid {
		t.Fatalf("restore must keep host_ref and clear recycled_at, got %v / %v", hostRef, recycledAt)
	}
	if !fake.running[name] || len(fake.removeCalls) != 0 {
		t.Fatal("a host that regained work must not be removed")
	}
}

func TestRuntimeHostRecycledRevivalPaths(t *testing.T) {
	requireRuntimeHostIdleSchema(t)
	box := rdcloudTestBox(t)
	userID, wsID := seedRuntimeHostUser(t, box, "rh-idle-revive@example.com", "rh-sub-idle-revive")
	fake := &fakeHostDriver{}
	p := newIdleTestProvisioner(fake, time.Hour)
	ctx := context.Background()
	uid, wid := parseUUID(userID), parseUUID(wsID)

	if _, err := testPool.Exec(ctx, `
		INSERT INTO runtime_host (user_id, workspace_id, status, recycled_at)
		VALUES ($1, $2, 'recycled', now())`, uid, wid); err != nil {
		t.Fatalf("seed recycled host: %v", err)
	}
	t.Cleanup(func() {
		_, _ = testPool.Exec(context.Background(), `DELETE FROM runtime_host WHERE user_id = $1`, uid)
	})

	// The reconciler must not undo its own reaping.
	if err := p.ensureHostsForUser(ctx, uid, false); err != nil {
		t.Fatalf("reconciler pass: %v", err)
	}
	if len(fake.ensureCalls) != 0 {
		t.Fatalf("reconciler rebuilt a recycled host (%d ensure calls)", len(fake.ensureCalls))
	}

	// A login is user intent: it revives with fresh credentials.
	if err := p.EnsureHostsForUser(ctx, uid); err != nil {
		t.Fatalf("login pass: %v", err)
	}
	if len(fake.ensureCalls) != 1 {
		t.Fatalf("login ensure calls = %d, want 1", len(fake.ensureCalls))
	}
	if secret := bootstrapEnvValue(fake.ensureCalls[0], "MULTICA_BOOTSTRAP_SECRET"); secret == "" {
		t.Fatal("revival must issue a fresh bootstrap secret")
	}
	var status string
	if err := testPool.QueryRow(ctx, `SELECT status FROM runtime_host WHERE user_id = $1 AND workspace_id = $2`,
		uid, wid).Scan(&status); err != nil {
		t.Fatalf("read revived host: %v", err)
	}
	if status != runtimeHostStatusProvisioning {
		t.Fatalf("revived status = %s, want provisioning", status)
	}
}

func TestTouchRuntimeHostTaskActivity(t *testing.T) {
	requireRuntimeHostIdleSchema(t)
	box := rdcloudTestBox(t)
	userID, wsID := seedRuntimeHostUser(t, box, "rh-touch@example.com", "rh-sub-touch")
	const name = "multica-host-touch"
	hostID, _ := insertActiveHost(t, userID, wsID, name, time.Now().Add(-48*time.Hour).UTC(), nil)
	ctx := context.Background()

	runtimeID := dbfx.Runtime(t, "rh touch rt", testutil.Cols{"workspace_id": wsID, "owner_id": userID})
	h := newRuntimeHostTestHandler(box)

	readClock := func() pgtype.Timestamptz {
		t.Helper()
		var got pgtype.Timestamptz
		if err := testPool.QueryRow(ctx, `SELECT last_task_at FROM runtime_host WHERE id = $1`,
			parseUUID(hostID)).Scan(&got); err != nil {
			t.Fatalf("read task clock: %v", err)
		}
		return got
	}
	before := readClock()

	h.touchRuntimeHostTaskActivity(ctx, parseUUID(runtimeID))

	after := readClock()
	if !after.Valid || !after.Time.After(before.Time) {
		t.Fatalf("task clock = %v (was %v), want a refreshed timestamp", after, before)
	}

	// A runtime owned by somebody else must not refresh this host's clock.
	foreignUser := dbfx.User(t, "RH Touch Foreign", "rh-touch-foreign@example.com")
	foreignRuntime := dbfx.Runtime(t, "rh touch foreign rt", testutil.Cols{"workspace_id": wsID, "owner_id": foreignUser})
	stamp := readClock()
	h.touchRuntimeHostTaskActivity(ctx, parseUUID(foreignRuntime))
	if got := readClock(); !got.Time.Equal(stamp.Time) {
		t.Fatalf("foreign runtime moved the clock: %v -> %v", stamp, got)
	}

	// Feature off: inert, no write.
	h.RuntimeHosts = nil
	h.touchRuntimeHostTaskActivity(ctx, parseUUID(runtimeID))
	if got := readClock(); !got.Time.Equal(stamp.Time) {
		t.Fatalf("disabled feature moved the clock: %v -> %v", stamp, got)
	}
}

// ---------------------------------------------------------------------------
// M4 — gateway virtual-key deregistration on teardown.
// ---------------------------------------------------------------------------

func TestRuntimeHostTeardownDeregistersGatewayKey(t *testing.T) {
	requireRuntimeHostIdleSchema(t)
	box := rdcloudTestBox(t)
	userID, wsID := seedRuntimeHostUser(t, box, "rh-idle-gw@example.com", "rh-sub-idle-gw")
	const name = "multica-host-idle-gw"
	fake := &fakeHostDriver{running: map[string]bool{name: true}}

	var calls int
	var gotMethod, gotPath, gotToken, gotBody string
	gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		gotMethod, gotPath = r.Method, r.URL.Path
		gotToken = r.Header.Get("X-Admin-Token")
		b, _ := io.ReadAll(r.Body)
		gotBody = string(b)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true,"removed":1}`))
	}))
	t.Cleanup(gw.Close)

	p := newIdleTestProvisioner(fake, time.Hour)
	p.GatewayURL = gw.URL
	p.GatewayAdminToken = "test-admin-token"
	p.HTTPClient = gw.Client()
	hostID, _ := insertActiveHost(t, userID, wsID, name, time.Now().Add(-48*time.Hour).UTC(), nil)

	p.recycleIdleHosts(context.Background())

	if calls != 1 {
		t.Fatalf("gateway deregister calls = %d, want 1", calls)
	}
	if gotMethod != http.MethodDelete || gotPath != "/admin/users" {
		t.Fatalf("gateway request = %s %s, want DELETE /admin/users", gotMethod, gotPath)
	}
	if gotToken != "test-admin-token" {
		t.Fatalf("admin token = %q, want test-admin-token", gotToken)
	}
	if !strings.Contains(gotBody, userID) {
		t.Fatalf("deregister body must key by user_id %s, got %s", userID, gotBody)
	}
	// Deregistration is part of a completed teardown: the host is finalized.
	if status, hostRef, _ := hostStatusOf(t, hostID); status != runtimeHostStatusRecycled || hostRef.Valid {
		t.Fatalf("host = status:%s host_ref:%v, want recycled and finalized", status, hostRef)
	}
}

func TestRuntimeHostTeardownGatewayFailureStillFinalizes(t *testing.T) {
	requireRuntimeHostIdleSchema(t)
	box := rdcloudTestBox(t)
	userID, wsID := seedRuntimeHostUser(t, box, "rh-idle-gwdown@example.com", "rh-sub-idle-gwdown")
	const name = "multica-host-idle-gwdown"
	fake := &fakeHostDriver{running: map[string]bool{name: true}}

	// A gateway that always 500s: deregistration is best effort and must not
	// block teardown, or an unavailable gateway would leak the container row.
	gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"error":"boom"}`))
	}))
	t.Cleanup(gw.Close)

	p := newIdleTestProvisioner(fake, time.Hour)
	p.GatewayURL = gw.URL
	p.GatewayAdminToken = "test-admin-token"
	p.HTTPClient = gw.Client()
	hostID, patID := insertActiveHost(t, userID, wsID, name, time.Now().Add(-48*time.Hour).UTC(), nil)

	p.recycleIdleHosts(context.Background())

	if status, hostRef, _ := hostStatusOf(t, hostID); status != runtimeHostStatusRecycled || hostRef.Valid {
		t.Fatalf("gateway 500 blocked teardown: status:%s host_ref:%v, want recycled/finalized", status, hostRef)
	}
	if fake.running[name] {
		t.Fatal("container must be removed even when the gateway is down")
	}
	var revoked bool
	if err := testPool.QueryRow(context.Background(), `SELECT revoked FROM personal_access_token WHERE id = $1`,
		parseUUID(patID)).Scan(&revoked); err != nil {
		t.Fatalf("read PAT: %v", err)
	}
	if !revoked {
		t.Fatal("PAT must be revoked even when the gateway is down")
	}
}

// ---------------------------------------------------------------------------
// M5-2 / M5-3 — shared toolchain download cache (mount + TTL reclamation).
// ---------------------------------------------------------------------------

func TestRuntimeHostBinds(t *testing.T) {
	if got := runtimeHostBinds(nil); got != nil {
		t.Fatalf("nil mounts must render nil binds, got %v", got)
	}
	mounts := []RuntimeHostMount{
		{Source: "/host/cache", Target: "/multica-cache"},
		{Source: "/host/ro", Target: "/data", ReadOnly: true},
		{Source: "", Target: "/skip"},  // missing source: skipped
		{Source: "/skip2", Target: ""}, // missing target: skipped
	}
	want := []string{"/host/cache:/multica-cache", "/host/ro:/data:ro"}
	if got := runtimeHostBinds(mounts); !reflect.DeepEqual(got, want) {
		t.Fatalf("binds = %v, want %v", got, want)
	}
}

func TestRuntimeHostCacheBucket(t *testing.T) {
	a := runtimeHostCacheBucket("multica/runtime-host:1")
	b := runtimeHostCacheBucket("multica/runtime-host:1")
	c := runtimeHostCacheBucket("multica/runtime-host:2")
	if a != b {
		t.Fatal("bucket name must be deterministic for the same image")
	}
	if a == c {
		t.Fatal("different image tags must map to different buckets")
	}
	if len(a) != 16 {
		t.Fatalf("bucket name length = %d, want 16", len(a))
	}
}

func TestRuntimeHostCacheTTLFromEnv(t *testing.T) {
	cases := []struct {
		raw  string
		want time.Duration
	}{
		{"", runtimeHostDefaultCacheTTL},
		{"168h", 168 * time.Hour},
		{"30m", 30 * time.Minute},
		{"168", 168 * time.Hour},
		{"0.5", 30 * time.Minute},
		{"0", 0},
		{"off", 0},
		{"disabled", 0},
		{" 72h ", 72 * time.Hour},
		{"-5h", runtimeHostDefaultCacheTTL},
		{"nonsense", runtimeHostDefaultCacheTTL},
	}
	for _, tc := range cases {
		if got := runtimeHostCacheTTLFromEnv(tc.raw); got != tc.want {
			t.Errorf("cacheTTLFromEnv(%q) = %s, want %s", tc.raw, got, tc.want)
		}
	}
}

func TestAttachCacheMount(t *testing.T) {
	dir := t.TempDir()
	p := &RuntimeHostProvisioner{Image: "img:1", CacheDir: dir}
	spec := RuntimeHostContainerSpec{Name: "h", Image: "img:1"}
	p.attachCacheMount(&spec)

	if len(spec.Mounts) != 1 {
		t.Fatalf("mounts = %d, want 1", len(spec.Mounts))
	}
	m := spec.Mounts[0]
	wantBucket := filepath.Join(dir, runtimeHostCacheBucket("img:1"))
	if m.Source != wantBucket || m.Target != runtimeHostCacheMountTarget || m.ReadOnly {
		t.Fatalf("mount = %+v, want source %s target %s rw", m, wantBucket, runtimeHostCacheMountTarget)
	}
	if info, err := os.Stat(wantBucket); err != nil || !info.IsDir() {
		t.Fatalf("cache bucket not created: %v", err)
	}
	if bootstrapEnvValue(spec, "MULTICA_CACHE_DIR") != runtimeHostCacheMountTarget {
		t.Fatal("MULTICA_CACHE_DIR env must point at the mount target")
	}

	// No cache root configured: the host provisions without a cache mount.
	off := &RuntimeHostProvisioner{Image: "img:1"}
	var spec2 RuntimeHostContainerSpec
	off.attachCacheMount(&spec2)
	if len(spec2.Mounts) != 0 || bootstrapEnvValue(spec2, "MULTICA_CACHE_DIR") != "" {
		t.Fatalf("disabled cache must add no mount/env, got %+v", spec2)
	}
}

// writeCacheStamp seeds a keep-alive stamp with an explicit mtime so the reaper's
// age comparison is deterministic.
func writeCacheStamp(t *testing.T, path string, mtime time.Time) {
	t.Helper()
	if err := os.WriteFile(path, []byte("stamp\n"), 0o600); err != nil {
		t.Fatalf("write stamp: %v", err)
	}
	if err := os.Chtimes(path, mtime, mtime); err != nil {
		t.Fatalf("chtimes stamp: %v", err)
	}
}

func TestReclaimStaleCaches(t *testing.T) {
	dir := t.TempDir()
	p := &RuntimeHostProvisioner{Image: "img:current", CacheDir: dir, CacheTTL: time.Hour}
	now := time.Now()
	current := runtimeHostCacheBucket("img:current")
	old := runtimeHostCacheBucket("img:old")
	fresh := runtimeHostCacheBucket("img:fresh")
	for _, b := range []string{current, old, fresh} {
		if err := os.MkdirAll(filepath.Join(dir, b), 0o700); err != nil {
			t.Fatalf("mkdir bucket: %v", err)
		}
	}
	// old: stamp 48h ago → reclaim. fresh: stamp now → keep. current: no stamp →
	// the reaper stamps the configured-image bucket itself, so it always survives.
	writeCacheStamp(t, filepath.Join(dir, old, runtimeHostCacheStamp), now.Add(-48*time.Hour))
	writeCacheStamp(t, filepath.Join(dir, fresh, runtimeHostCacheStamp), now)

	p.reclaimStaleCaches(context.Background())

	if _, err := os.Stat(filepath.Join(dir, old)); !os.IsNotExist(err) {
		t.Fatalf("stale bucket must be reclaimed, stat err = %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, fresh)); err != nil {
		t.Fatalf("fresh bucket must survive: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, current, runtimeHostCacheStamp)); err != nil {
		t.Fatalf("configured-image bucket must be stamped and kept: %v", err)
	}
}

func TestReclaimStaleCachesNoStampFallsBackToDirMtime(t *testing.T) {
	dir := t.TempDir()
	p := &RuntimeHostProvisioner{Image: "img:current", CacheDir: dir, CacheTTL: time.Hour}
	orphan := runtimeHostCacheBucket("img:orphan")
	bucket := filepath.Join(dir, orphan)
	if err := os.MkdirAll(bucket, 0o700); err != nil {
		t.Fatalf("mkdir bucket: %v", err)
	}
	// No stamp file (a bucket whose container never started): age from dir mtime.
	old := time.Now().Add(-48 * time.Hour)
	if err := os.Chtimes(bucket, old, old); err != nil {
		t.Fatalf("chtimes bucket: %v", err)
	}
	p.reclaimStaleCaches(context.Background())
	if _, err := os.Stat(bucket); !os.IsNotExist(err) {
		t.Fatalf("stampless stale bucket must be reclaimed, stat err = %v", err)
	}
}

func TestReclaimStaleCachesDisabled(t *testing.T) {
	dir := t.TempDir()
	old := runtimeHostCacheBucket("img:old")
	bucket := filepath.Join(dir, old)
	if err := os.MkdirAll(bucket, 0o700); err != nil {
		t.Fatalf("mkdir bucket: %v", err)
	}
	writeCacheStamp(t, filepath.Join(bucket, runtimeHostCacheStamp), time.Now().Add(-48*time.Hour))

	// CacheTTL=0: reaper off, nothing removed.
	p := &RuntimeHostProvisioner{Image: "img:current", CacheDir: dir, CacheTTL: 0}
	p.reclaimStaleCaches(context.Background())
	if _, err := os.Stat(bucket); err != nil {
		t.Fatalf("CacheTTL=0 must not reclaim: %v", err)
	}

	// No cache root: inert.
	off := &RuntimeHostProvisioner{Image: "img:current", CacheDir: "", CacheTTL: time.Hour}
	off.reclaimStaleCaches(context.Background())
	if _, err := os.Stat(bucket); err != nil {
		t.Fatalf("empty CacheDir must be inert: %v", err)
	}
}

// grayProvisioner builds a provisioner whose default driver is k8s (fakeK8s)
// with docker (fakeDocker) as the fallback for pre-existing rows.
func grayProvisioner(fakeK8s, fakeDocker *fakeHostDriver) *RuntimeHostProvisioner {
	return &RuntimeHostProvisioner{
		DB:                 testPool,
		Queries:            testHandler.Queries,
		Driver:             fakeK8s,
		DriverName:         "k8s",
		FallbackDriver:     fakeDocker,
		FallbackDriverName: "docker",
		Image:              "rh-test-image",
		ServerURL:          "http://multica-server:8080",
	}
}

func seedGrayHostRow(t *testing.T, userID, wsID, driver, hostRef, status string) {
	t.Helper()
	if _, err := testPool.Exec(context.Background(), `
		INSERT INTO runtime_host (user_id, workspace_id, driver, host_ref, status)
		VALUES ($1, $2, $3, $4, $5)`,
		parseUUID(userID), parseUUID(wsID), driver, hostRef, status); err != nil {
		t.Fatalf("seed gray host row: %v", err)
	}
	t.Cleanup(func() {
		_, _ = testPool.Exec(context.Background(), `DELETE FROM runtime_host WHERE user_id = $1`, parseUUID(userID))
	})
}

func hostRowDriver(t *testing.T, userID, wsID string) string {
	t.Helper()
	var driver string
	if err := testPool.QueryRow(context.Background(), `
		SELECT driver FROM runtime_host WHERE user_id = $1 AND workspace_id = $2`,
		parseUUID(userID), parseUUID(wsID)).Scan(&driver); err != nil {
		t.Fatalf("read host driver: %v", err)
	}
	return driver
}

// Switching the default driver must not tear down or migrate live hosts of
// the other engine: automatic paths keep the row's recorded driver, and only
// a user-initiated force rebuild adopts the new default.
func TestRuntimeHostGrayKeepsExistingDriver(t *testing.T) {
	requireRuntimeHostSchema(t)
	userID := dbfx.User(t, "RH Gray User", "rh-gray@example.com")
	wsID := dbfx.Workspace(t, "RH Gray WS", "rh-"+userID[:8])
	dbfx.Member(t, wsID, userID, "owner")
	name := "multica-host-" + userID[:8] + "-" + wsID[:8]
	seedGrayHostRow(t, userID, wsID, "docker", name, "active")

	fakeK8s, fakeDocker := &fakeHostDriver{}, &fakeHostDriver{}
	fakeDocker.running = map[string]bool{name: true}
	p := grayProvisioner(fakeK8s, fakeDocker)
	ctx := context.Background()
	uid, wid := parseUUID(userID), parseUUID(wsID)

	// Healthy docker host: inspected via the fallback, never re-provisioned.
	if err := p.EnsureHostsForUser(ctx, uid); err != nil {
		t.Fatalf("healthy ensure: %v", err)
	}
	if len(fakeK8s.ensureCalls) != 0 || len(fakeDocker.ensureCalls) != 0 {
		t.Fatalf("healthy host must not be re-provisioned: k8s=%d docker=%d", len(fakeK8s.ensureCalls), len(fakeDocker.ensureCalls))
	}

	// Confirmed dead: recovered on the SAME engine, row stays docker.
	fakeDocker.running[name] = false
	if err := p.EnsureHostsForUser(ctx, uid); err != nil {
		t.Fatalf("recovery ensure: %v", err)
	}
	if len(fakeDocker.ensureCalls) != 1 || len(fakeK8s.ensureCalls) != 0 {
		t.Fatalf("recovery must stay on docker: k8s=%d docker=%d", len(fakeK8s.ensureCalls), len(fakeDocker.ensureCalls))
	}
	if d := hostRowDriver(t, userID, wsID); d != "docker" {
		t.Fatalf("driver after automatic recovery = %s, want docker", d)
	}

	// Force rebuild is user intent: adopts the configured default (k8s).
	if err := p.ensureHost(ctx, uid, wid, true, true); err != nil {
		t.Fatalf("force rebuild: %v", err)
	}
	if len(fakeK8s.ensureCalls) != 1 {
		t.Fatalf("force rebuild must use the default driver: k8s=%d", len(fakeK8s.ensureCalls))
	}
	if d := hostRowDriver(t, userID, wsID); d != "k8s" {
		t.Fatalf("driver after force rebuild = %s, want k8s", d)
	}
}

// A brand-new host provisions on the configured default driver.
func TestRuntimeHostGrayNewHostUsesDefault(t *testing.T) {
	requireRuntimeHostSchema(t)
	userID := dbfx.User(t, "RH Gray New User", "rh-gray-new@example.com")
	wsID := dbfx.Workspace(t, "RH Gray New WS", "rh-"+userID[:8])
	dbfx.Member(t, wsID, userID, "owner")
	t.Cleanup(func() {
		_, _ = testPool.Exec(context.Background(), `DELETE FROM runtime_host WHERE user_id = $1`, parseUUID(userID))
	})

	fakeK8s, fakeDocker := &fakeHostDriver{}, &fakeHostDriver{}
	p := grayProvisioner(fakeK8s, fakeDocker)
	if err := p.EnsureHostsForUser(context.Background(), parseUUID(userID)); err != nil {
		t.Fatalf("ensure: %v", err)
	}
	if len(fakeK8s.ensureCalls) != 1 || len(fakeDocker.ensureCalls) != 0 {
		t.Fatalf("new host must use the default driver: k8s=%d docker=%d", len(fakeK8s.ensureCalls), len(fakeDocker.ensureCalls))
	}
	if d := hostRowDriver(t, userID, wsID); d != "k8s" {
		t.Fatalf("driver = %s, want k8s", d)
	}
}

// An idle-recycled host stays down for the background reconciler, but a user
// login revival rebuilds it on the configured default driver.
func TestRuntimeHostGrayRecycledRevivalAdoptsDefault(t *testing.T) {
	requireRuntimeHostSchema(t)
	userID := dbfx.User(t, "RH Gray Revive User", "rh-gray-revive@example.com")
	wsID := dbfx.Workspace(t, "RH Gray Revive WS", "rh-"+userID[:8])
	dbfx.Member(t, wsID, userID, "owner")
	seedGrayHostRow(t, userID, wsID, "docker", "", "recycled")

	fakeK8s, fakeDocker := &fakeHostDriver{}, &fakeHostDriver{}
	p := grayProvisioner(fakeK8s, fakeDocker)
	ctx := context.Background()
	uid, wid := parseUUID(userID), parseUUID(wsID)

	// Reconciler path: must not undo its own reclamation.
	if err := p.ensureHost(ctx, uid, wid, false, false); err != nil {
		t.Fatalf("reconciler ensure: %v", err)
	}
	if len(fakeK8s.ensureCalls) != 0 || len(fakeDocker.ensureCalls) != 0 {
		t.Fatal("reconciler must not revive a recycled host")
	}

	// User intent (login): revival adopts the default driver.
	if err := p.EnsureHostsForUser(ctx, uid); err != nil {
		t.Fatalf("revival ensure: %v", err)
	}
	if len(fakeK8s.ensureCalls) != 1 || len(fakeDocker.ensureCalls) != 0 {
		t.Fatalf("revival must use the default driver: k8s=%d docker=%d", len(fakeK8s.ensureCalls), len(fakeDocker.ensureCalls))
	}
	if d := hostRowDriver(t, userID, wsID); d != "k8s" {
		t.Fatalf("driver after revival = %s, want k8s", d)
	}
}
