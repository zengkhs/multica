package handler

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/multica-ai/multica/server/internal/testutil"
	"github.com/multica-ai/multica/server/internal/util/secretbox"
)

const rdcloudTestRefreshURL = "https://srdcloud.example.com/api/usercenterbackend/oauth/access_token"

// setRdcloudRefreshTestEnv adds the keep-alive endpoint on top of the SSO env.
func setRdcloudRefreshTestEnv(t *testing.T) {
	t.Helper()
	setRdcloudTestEnv(t)
	t.Setenv("RDCLOUD_REFRESH_URL", rdcloudTestRefreshURL)
}

func rdcloudTestBox(t *testing.T) *secretbox.Box {
	t.Helper()
	box, err := secretbox.New(bytes.Repeat([]byte{11}, 32))
	if err != nil {
		t.Fatalf("secretbox: %v", err)
	}
	return box
}

// rdcloudLifecycleColumns reports whether migration 782 has been applied, so
// lifecycle tests skip on an older schema instead of failing spuriously.
func rdcloudLifecycleColumns(t *testing.T) bool {
	t.Helper()
	var exists bool
	if err := testPool.QueryRow(context.Background(), `
		SELECT EXISTS (
			SELECT 1 FROM information_schema.columns
			WHERE table_name = 'rdcloud_identity' AND column_name = 'status'
		)`).Scan(&exists); err != nil {
		t.Fatalf("probe rdcloud_identity.status: %v", err)
	}
	return exists
}

// seedRdcloudIdentity inserts a bound identity with sealed tokens and a
// caller-chosen expiry / keep-alive clock, returning the cleanup-registered
// user ID.
func seedRdcloudIdentity(t *testing.T, box *secretbox.Box, email, subject, access, refresh string, expiresAt, lastRefresh any) string {
	t.Helper()
	userID := dbfx.User(t, "Rdcloud Lifecycle User", email)
	t.Cleanup(func() {
		_, _ = testPool.Exec(context.Background(), `DELETE FROM rdcloud_identity WHERE user_id = $1`, userID)
	})
	accessEnc, err := box.Seal([]byte(access))
	if err != nil {
		t.Fatal(err)
	}
	refreshEnc, err := box.Seal([]byte(refresh))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := testPool.Exec(context.Background(), `
		INSERT INTO rdcloud_identity (user_id, rdcloud_user_id, email, access_token_enc, refresh_token_enc, token_expires_at, status, last_refresh_at)
		VALUES ($1, $2, $3, $4, $5, $6, 'active', $7)`,
		parseUUID(userID), subject, email, accessEnc, refreshEnc, expiresAt, lastRefresh); err != nil {
		t.Fatalf("seed rdcloud_identity: %v", err)
	}
	return userID
}

func TestRdcloudStatusUnboundWithoutDB(t *testing.T) {
	h := newTestHandler(Config{})
	h.DB = nil
	req := httptest.NewRequest(http.MethodGet, "/api/rdcloud/status", nil)
	req.Header.Set("X-User-ID", "00000000-0000-0000-0000-000000000001")
	var got RdcloudStatusResponse
	testutil.Call(t, h.GetRdcloudStatus, req).Want(http.StatusOK).JSON(&got)
	if got.Bound || got.Status != "" {
		t.Fatalf("unbound status = %+v, want bound=false", got)
	}
}

func TestRdcloudStatusRequiresAuth(t *testing.T) {
	h := newTestHandler(Config{})
	req := httptest.NewRequest(http.MethodGet, "/api/rdcloud/status", nil)
	testutil.Call(t, h.GetRdcloudStatus, req).Want(http.StatusUnauthorized)
}

func TestRdcloudStatusBoundAndUnbound(t *testing.T) {
	if testHandler == nil || testPool == nil {
		t.Skip("database not available")
	}
	if !rdcloudIdentityTable(t) || !rdcloudLifecycleColumns(t) {
		t.Skip("migrations 781/782 not applied")
	}
	box := rdcloudTestBox(t)
	expires := time.Now().Add(25 * time.Minute).UTC()
	userID := seedRdcloudIdentity(t, box, "rdcloud-status-bound@example.com", "srd-status-1", "a", "r", expires, time.Now().UTC())

	h := newTestHandler(Config{})
	h.DB = testPool

	req := httptest.NewRequest(http.MethodGet, "/api/rdcloud/status", nil)
	req.Header.Set("X-User-ID", userID)
	var got RdcloudStatusResponse
	testutil.Call(t, h.GetRdcloudStatus, req).Want(http.StatusOK).JSON(&got)
	if !got.Bound || got.Status != "active" || got.ExpiresAt == "" {
		t.Fatalf("bound status = %+v, want active with expires_at", got)
	}

	// A user who never signed in through srdcloud reads bound=false.
	other := dbfx.User(t, "Rdcloud Unbound User", "rdcloud-status-unbound@example.com")
	req2 := httptest.NewRequest(http.MethodGet, "/api/rdcloud/status", nil)
	req2.Header.Set("X-User-ID", other)
	var got2 RdcloudStatusResponse
	testutil.Call(t, h.GetRdcloudStatus, req2).Want(http.StatusOK).JSON(&got2)
	if got2.Bound {
		t.Fatalf("unbound user read %+v, want bound=false", got2)
	}
}

// The refresh grant must carry the vendor's custom grant_type and the sealed
// refresh token, and accept the vendor's form-encoded x_cf_* response.
func TestPostRdcloudRefreshWireContract(t *testing.T) {
	setRdcloudRefreshTestEnv(t)
	h := newTestHandler(Config{})
	h.rdcloudOAuthHTTPClient = &http.Client{Transport: rdcloudRoundTripper(func(req *http.Request) (*http.Response, error) {
		if req.URL.String() != rdcloudTestRefreshURL {
			t.Fatalf("refresh hit %s, want the configured refresh endpoint", req.URL)
		}
		if req.Method != http.MethodPost {
			t.Fatalf("refresh method = %s, want POST", req.Method)
		}
		if err := req.ParseForm(); err != nil {
			t.Fatal(err)
		}
		want := map[string]string{
			"grant_type":         "refresh_x_cf_token",
			"client_id":          "test-client",
			"client_secret":     "test-secret",
			"x_cf_refresh_token": "old-refresh",
		}
		for k, v := range want {
			if got := req.PostForm.Get(k); got != v {
				t.Errorf("refresh form %s = %q, want %q", k, got, v)
			}
		}
		return rdcloudResponse(req, http.StatusOK,
			`x_cf_token=new-access&x_cf_refresh_token=new-refresh&x_cf_token_expires_in=1800`), nil
	})}
	tok, outcome := h.postRdcloudRefresh(context.Background(), rdcloudTestRefreshURL, "test-client", "test-secret", "old-refresh")
	if outcome != rdcloudRefreshOK {
		t.Fatalf("outcome = %v, want OK", outcome)
	}
	if tok.AccessToken != "new-access" || tok.RefreshToken != "new-refresh" || tok.ExpiresIn != 1800 {
		t.Fatalf("parsed refresh response = %+v", tok)
	}
}

func TestPostRdcloudRefreshOutcomeClassification(t *testing.T) {
	setRdcloudRefreshTestEnv(t)
	tests := []struct {
		name   string
		status int
		body   string
		want   rdcloudRefreshOutcome
	}{
		{"invalid grant json", 400, `{"error":"invalid_grant"}`, rdcloudRefreshRejected},
		{"invalid grant form", 400, `error=invalid_grant`, rdcloudRefreshRejected},
		{"invalid grant on 200", 200, `{"error":"invalid_grant"}`, rdcloudRefreshRejected},
		{"unauthorized", 401, `{"error":"unauthenticated"}`, rdcloudRefreshRejected},
		{"forbidden", 403, `{"error":"forbidden"}`, rdcloudRefreshRejected},
		{"server error", 500, `{"error":"internal"}`, rdcloudRefreshTransient},
		{"rate limited", 429, `{"error":"rate_limited"}`, rdcloudRefreshTransient},
		{"malformed success", 200, `{`, rdcloudRefreshTransient},
		{"empty success", 200, `{}`, rdcloudRefreshTransient},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newTestHandler(Config{})
			h.rdcloudOAuthHTTPClient = &http.Client{Transport: rdcloudRoundTripper(func(req *http.Request) (*http.Response, error) {
				return rdcloudResponse(req, tt.status, tt.body), nil
			})}
			_, got := h.postRdcloudRefresh(context.Background(), rdcloudTestRefreshURL, "test-client", "test-secret", "old-refresh")
			if got != tt.want {
				t.Fatalf("outcome = %v, want %v", got, tt.want)
			}
		})
	}
}

// A successful refresh persists the ROTATED pair (the old refresh token is
// dead the moment the vendor answers), resets the keep-alive clock and keeps
// the identity active.
func TestRdcloudRefreshRotatesTokens(t *testing.T) {
	if testHandler == nil || testPool == nil {
		t.Skip("database not available")
	}
	if !rdcloudIdentityTable(t) || !rdcloudLifecycleColumns(t) {
		t.Skip("migrations 781/782 not applied")
	}
	setRdcloudRefreshTestEnv(t)
	box := rdcloudTestBox(t)
	// Already expired: unambiguously due.
	userID := seedRdcloudIdentity(t, box, "rdcloud-refresh-rotate@example.com", "srd-rot-1",
		"old-access", "old-refresh", time.Now().Add(-time.Minute).UTC(), time.Now().Add(-25*time.Hour).UTC())

	h := newTestHandler(Config{})
	h.RdcloudSecretBox = box
	h.rdcloudOAuthHTTPClient = &http.Client{Transport: rdcloudRoundTripper(func(req *http.Request) (*http.Response, error) {
		if err := req.ParseForm(); err != nil {
			t.Fatal(err)
		}
		if req.PostForm.Get("x_cf_refresh_token") != "old-refresh" {
			t.Fatal("refresh did not present the stored refresh token")
		}
		return rdcloudResponse(req, http.StatusOK,
			`{"x_cf_token":"new-access","x_cf_refresh_token":"new-refresh","x_cf_token_expires_in":1800}`), nil
	})}
	h.refreshRdcloudIdentity(context.Background(), testPool, parseUUID(userID), rdcloudTestRefreshURL, "test-client", "test-secret")

	var status string
	var accessEnc, refreshEnc []byte
	var expiresAt, lastRefresh time.Time
	if err := testPool.QueryRow(context.Background(), `
		SELECT status, access_token_enc, refresh_token_enc, token_expires_at, last_refresh_at
		FROM rdcloud_identity WHERE user_id = $1`, parseUUID(userID)).
		Scan(&status, &accessEnc, &refreshEnc, &expiresAt, &lastRefresh); err != nil {
		t.Fatalf("read refreshed identity: %v", err)
	}
	if status != "active" {
		t.Fatalf("status = %q, want active", status)
	}
	for _, tc := range []struct{ name string; enc []byte; want string }{
		{"access", accessEnc, "new-access"},
		{"refresh", refreshEnc, "new-refresh"},
	} {
		opened, err := box.Open(tc.enc)
		if err != nil || string(opened) != tc.want {
			t.Fatalf("%s token = %q (err %v), want the rotated %q", tc.name, opened, err, tc.want)
		}
	}
	if time.Until(expiresAt) <= 0 {
		t.Fatal("token_expires_at must move into the future")
	}
	if time.Since(lastRefresh) > time.Minute {
		t.Fatal("last_refresh_at must reset the keep-alive clock")
	}
}

// Standard OAuth semantics: a response without a refresh token keeps the old
// one. Blanking it would destroy the only copy of the lineage.
func TestRdcloudRefreshKeepsOldRefreshWhenAbsent(t *testing.T) {
	if testHandler == nil || testPool == nil {
		t.Skip("database not available")
	}
	if !rdcloudIdentityTable(t) || !rdcloudLifecycleColumns(t) {
		t.Skip("migrations 781/782 not applied")
	}
	setRdcloudRefreshTestEnv(t)
	box := rdcloudTestBox(t)
	userID := seedRdcloudIdentity(t, box, "rdcloud-refresh-keep@example.com", "srd-keep-1",
		"old-access", "old-refresh", time.Now().Add(-time.Minute).UTC(), nil)

	h := newTestHandler(Config{})
	h.RdcloudSecretBox = box
	calls := 0
	h.rdcloudOAuthHTTPClient = &http.Client{Transport: rdcloudRoundTripper(func(req *http.Request) (*http.Response, error) {
		calls++
		return rdcloudResponse(req, http.StatusOK, `{"access_token":"new-access","expires_in":1800}`), nil
	})}
	h.refreshRdcloudIdentity(context.Background(), testPool, parseUUID(userID), rdcloudTestRefreshURL, "test-client", "test-secret")
	// Guard against a false pass: if the row lock never engaged, the preserved
	// token below would prove nothing.
	if calls != 1 {
		t.Fatalf("refresh endpoint calls = %d, want 1", calls)
	}

	var refreshEnc []byte
	if err := testPool.QueryRow(context.Background(),
		`SELECT refresh_token_enc FROM rdcloud_identity WHERE user_id = $1`, parseUUID(userID)).Scan(&refreshEnc); err != nil {
		t.Fatal(err)
	}
	opened, err := box.Open(refreshEnc)
	if err != nil || string(opened) != "old-refresh" {
		t.Fatalf("refresh token = %q (err %v), want the preserved old value", opened, err)
	}
}

// A definitively rejected refresh marks the identity expired, clears the dead
// tokens and notifies the user's workspace inbox. The Multica session itself
// is untouched — re-login is the only repair.
func TestRdcloudRefreshRejectedMarksExpiredAndNotifies(t *testing.T) {
	if testHandler == nil || testPool == nil {
		t.Skip("database not available")
	}
	if !rdcloudIdentityTable(t) || !rdcloudLifecycleColumns(t) {
		t.Skip("migrations 781/782 not applied")
	}
	setRdcloudRefreshTestEnv(t)
	box := rdcloudTestBox(t)
	userID := seedRdcloudIdentity(t, box, "rdcloud-refresh-dead@example.com", "srd-dead-1",
		"old-access", "old-refresh", time.Now().Add(-time.Minute).UTC(), nil)
	wsID := dbfx.Workspace(t, "Rdcloud Expired WS", "rdcloud-expired-ws")
	dbfx.Member(t, wsID, userID, "member")
	t.Cleanup(func() {
		_, _ = testPool.Exec(context.Background(), `DELETE FROM inbox_item WHERE recipient_id = $1 AND type = 'rdcloud_auth_expired'`, parseUUID(userID))
	})

	h := newTestHandler(Config{})
	h.Queries = testHandler.Queries
	h.RdcloudSecretBox = box
	h.rdcloudOAuthHTTPClient = &http.Client{Transport: rdcloudRoundTripper(func(req *http.Request) (*http.Response, error) {
		return rdcloudResponse(req, http.StatusBadRequest, `{"error":"invalid_grant"}`), nil
	})}
	h.refreshRdcloudIdentity(context.Background(), testPool, parseUUID(userID), rdcloudTestRefreshURL, "test-client", "test-secret")

	var status string
	var accessEnc, refreshEnc []byte
	var expiresAt *time.Time
	if err := testPool.QueryRow(context.Background(), `
		SELECT status, access_token_enc, refresh_token_enc, token_expires_at
		FROM rdcloud_identity WHERE user_id = $1`, parseUUID(userID)).
		Scan(&status, &accessEnc, &refreshEnc, &expiresAt); err != nil {
		t.Fatal(err)
	}
	if status != "expired" || accessEnc != nil || refreshEnc != nil || expiresAt != nil {
		t.Fatalf("rejected refresh left status=%q tokens=%v/%v expires=%v, want expired with cleared tokens",
			status, accessEnc != nil, refreshEnc != nil, expiresAt)
	}
	var notices int
	if err := testPool.QueryRow(context.Background(), `
		SELECT count(*) FROM inbox_item
		WHERE recipient_id = $1 AND type = 'rdcloud_auth_expired' AND workspace_id = $2`,
		parseUUID(userID), parseUUID(wsID)).Scan(&notices); err != nil {
		t.Fatal(err)
	}
	if notices != 1 {
		t.Fatalf("expired notices = %d, want 1", notices)
	}
}

// Transient failures leave the lineage untouched for the next tick.
func TestRdcloudRefreshTransientKeepsLineage(t *testing.T) {
	if testHandler == nil || testPool == nil {
		t.Skip("database not available")
	}
	if !rdcloudIdentityTable(t) || !rdcloudLifecycleColumns(t) {
		t.Skip("migrations 781/782 not applied")
	}
	setRdcloudRefreshTestEnv(t)
	box := rdcloudTestBox(t)
	userID := seedRdcloudIdentity(t, box, "rdcloud-refresh-transient@example.com", "srd-tr-1",
		"old-access", "old-refresh", time.Now().Add(-time.Minute).UTC(), nil)

	h := newTestHandler(Config{})
	h.RdcloudSecretBox = box
	calls := 0
	h.rdcloudOAuthHTTPClient = &http.Client{Transport: rdcloudRoundTripper(func(req *http.Request) (*http.Response, error) {
		calls++
		return rdcloudResponse(req, http.StatusServiceUnavailable, `{"error":"temporarily_unavailable"}`), nil
	})}
	h.refreshRdcloudIdentity(context.Background(), testPool, parseUUID(userID), rdcloudTestRefreshURL, "test-client", "test-secret")
	// Guard against a false pass: "untouched" must mean the refresh was
	// attempted and failed transiently, not that the lock never engaged.
	if calls != 1 {
		t.Fatalf("refresh endpoint calls = %d, want 1", calls)
	}

	var status string
	var refreshEnc []byte
	var lastRefresh *time.Time
	if err := testPool.QueryRow(context.Background(), `
		SELECT status, refresh_token_enc, last_refresh_at FROM rdcloud_identity WHERE user_id = $1`, parseUUID(userID)).
		Scan(&status, &refreshEnc, &lastRefresh); err != nil {
		t.Fatal(err)
	}
	if status != "active" || refreshEnc == nil || lastRefresh != nil {
		t.Fatalf("transient failure mutated the lineage: status=%q refresh=%v lastRefresh=%v", status, refreshEnc != nil, lastRefresh)
	}
}

// The daily keep-alive: a token far from expiry but untouched for over 24h is
// still due, so the 7-day sliding refresh window never closes on idle accounts.
func TestRdcloudSweepKeepAlive(t *testing.T) {
	if testHandler == nil || testPool == nil {
		t.Skip("database not available")
	}
	if !rdcloudIdentityTable(t) || !rdcloudLifecycleColumns(t) {
		t.Skip("migrations 781/782 not applied")
	}
	setRdcloudRefreshTestEnv(t)
	box := rdcloudTestBox(t)
	userID := seedRdcloudIdentity(t, box, "rdcloud-keepalive@example.com", "srd-ka-1",
		"old-access", "old-refresh", time.Now().Add(20*time.Minute).UTC(), time.Now().Add(-25*time.Hour).UTC())

	h := newTestHandler(Config{})
	h.RdcloudSecretBox = box
	calls := 0
	h.rdcloudOAuthHTTPClient = &http.Client{Transport: rdcloudRoundTripper(func(req *http.Request) (*http.Response, error) {
		calls++
		return rdcloudResponse(req, http.StatusOK, `{"access_token":"new-access","refresh_token":"new-refresh","expires_in":1800}`), nil
	})}
	h.sweepRdcloudRefresh(context.Background(), testPool, rdcloudTestRefreshURL, "test-client", "test-secret")
	if calls == 0 {
		t.Fatal("keep-alive sweep skipped an identity untouched for 25h")
	}
	var lastRefresh time.Time
	if err := testPool.QueryRow(context.Background(),
		`SELECT last_refresh_at FROM rdcloud_identity WHERE user_id = $1`, parseUUID(userID)).Scan(&lastRefresh); err != nil {
		t.Fatal(err)
	}
	if time.Since(lastRefresh) > time.Minute {
		t.Fatal("keep-alive sweep did not reset the clock")
	}
}

// A fresh sign-in resets an expired identity to active with a new lineage.
func TestRdcloudReloginRevivesExpiredIdentity(t *testing.T) {
	if testHandler == nil || testPool == nil {
		t.Skip("database not available")
	}
	if !rdcloudIdentityTable(t) || !rdcloudLifecycleColumns(t) {
		t.Skip("migrations 781/782 not applied")
	}
	setRdcloudTestEnv(t)
	box := rdcloudTestBox(t)
	email := "rdcloud-revive@example.com"
	userID := seedRdcloudIdentity(t, box, email, "srd-revive-1", "old-access", "old-refresh", nil, nil)
	if _, err := testPool.Exec(context.Background(),
		`UPDATE rdcloud_identity SET status = 'expired', access_token_enc = NULL, refresh_token_enc = NULL WHERE user_id = $1`,
		parseUUID(userID)); err != nil {
		t.Fatal(err)
	}

	h := newTestHandler(Config{AllowSignup: true})
	h.Queries = testHandler.Queries
	h.DB = testPool
	h.RdcloudSecretBox = box
	h.rdcloudOAuthHTTPClient = &http.Client{Transport: rdcloudRoundTripper(func(req *http.Request) (*http.Response, error) {
		switch req.URL.String() {
		case rdcloudTestTokenURL:
			return rdcloudResponse(req, http.StatusOK, `{"access_token":"fresh-access","refresh_token":"fresh-refresh","expires_in":1800}`), nil
		case rdcloudTestUserinfoURL:
			return rdcloudResponse(req, http.StatusOK, `{"sub":"srd-revive-1","email":"`+email+`"}`), nil
		default:
			t.Fatalf("unexpected srdcloud OAuth request: %s", req.URL)
			return nil, nil
		}
	})}
	req := httptest.NewRequest(http.MethodPost, "/auth/rdcloud", strings.NewReader(`{"code":"test-code"}`))
	testutil.Call(t, h.RdcloudLogin, req).Want(http.StatusOK)

	var status string
	var refreshEnc []byte
	if err := testPool.QueryRow(context.Background(),
		`SELECT status, refresh_token_enc FROM rdcloud_identity WHERE user_id = $1`, parseUUID(userID)).
		Scan(&status, &refreshEnc); err != nil {
		t.Fatal(err)
	}
	if status != "active" || refreshEnc == nil {
		t.Fatalf("re-login left status=%q refresh=%v, want active with a new lineage", status, refreshEnc != nil)
	}
	opened, err := box.Open(refreshEnc)
	if err != nil || string(opened) != "fresh-refresh" {
		t.Fatalf("revived refresh token = %q (err %v), want fresh-refresh", opened, err)
	}
}

// Without refresh config or an at-rest key the loop must return immediately
// instead of ticking forever.
func TestRdcloudRefresherDisabledGates(t *testing.T) {
	for _, missing := range []string{"RDCLOUD_REFRESH_URL", "RDCLOUD_CLIENT_ID", "RDCLOUD_CLIENT_SECRET"} {
		t.Run(missing, func(t *testing.T) {
			setRdcloudRefreshTestEnv(t)
			t.Setenv(missing, "")
			h := newTestHandler(Config{})
			h.RdcloudSecretBox = rdcloudTestBox(t)
			done := make(chan struct{})
			go func() {
				h.RunRdcloudTokenRefresher(context.Background(), nil)
				close(done)
			}()
			select {
			case <-done:
			case <-time.After(2 * time.Second):
				t.Fatalf("refresher kept running with %s unset", missing)
			}
		})
	}
	t.Run("no secret box", func(t *testing.T) {
		setRdcloudRefreshTestEnv(t)
		h := newTestHandler(Config{})
		h.RdcloudSecretBox = nil
		done := make(chan struct{})
		go func() {
			h.RunRdcloudTokenRefresher(context.Background(), nil)
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatal("refresher kept running without an at-rest key")
		}
	})
}
