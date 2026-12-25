package handler

import (
	"context"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/multica-ai/multica/server/internal/testutil"
)

func TestDeterministicRuntimeHostDaemonID(t *testing.T) {
	uid1 := parseUUID("11111111-2222-3333-4444-555555555555")
	wid1 := parseUUID("aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee")
	wid2 := parseUUID("bbbbbbbb-bbbb-cccc-dddd-eeeeeeeeeeee")

	a := deterministicRuntimeHostDaemonID(uid1, wid1)
	b := deterministicRuntimeHostDaemonID(uid1, wid1)
	if a != b {
		t.Fatalf("deterministicRuntimeHostDaemonID not stable: %s != %s", a, b)
	}
	if _, err := uuid.Parse(a); err != nil {
		t.Fatalf("deterministicRuntimeHostDaemonID %q is not a UUID: %v", a, err)
	}
	if c := deterministicRuntimeHostDaemonID(uid1, wid2); c == a {
		t.Fatalf("different workspaces produced same daemon id: %s", c)
	}
}

func TestSelectRuntimeHostDaemonCandidate(t *testing.T) {
	t0 := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)
	t1 := t0.Add(24 * time.Hour)
	t2 := t0.Add(48 * time.Hour)

	t.Run("empty candidates", func(t *testing.T) {
		chosen, legacy := selectRuntimeHostDaemonCandidate(nil)
		if chosen != "" || len(legacy) != 0 {
			t.Fatalf("got (%q, %v), want empty", chosen, legacy)
		}
	})

	t.Run("picks latest and sorts legacy deterministically", func(t *testing.T) {
		chosen, legacy := selectRuntimeHostDaemonCandidate([]runtimeHostDaemonCandidate{
			{DaemonID: "d-older", LastSeenAt: t0},
			{DaemonID: "d-newest", LastSeenAt: t2},
			{DaemonID: "d-mid", LastSeenAt: t1},
			{DaemonID: "d-older", LastSeenAt: t1.Add(-time.Minute)}, // duplicate id with older beat
			{DaemonID: "  ", LastSeenAt: t2},                        // blank ignored
		})
		if chosen != "d-newest" {
			t.Fatalf("chosen = %q, want d-newest", chosen)
		}
		want := []string{"d-mid", "d-older"}
		if len(legacy) != len(want) || legacy[0] != want[0] || legacy[1] != want[1] {
			t.Fatalf("legacy = %v, want %v", legacy, want)
		}
	})

	t.Run("ties broken by daemon_id ascending", func(t *testing.T) {
		chosen, legacy := selectRuntimeHostDaemonCandidate([]runtimeHostDaemonCandidate{
			{DaemonID: "d-bbb", LastSeenAt: t1},
			{DaemonID: "d-aaa", LastSeenAt: t1},
		})
		if chosen != "d-aaa" || len(legacy) != 1 || legacy[0] != "d-bbb" {
			t.Fatalf("got (%q, %v), want (d-aaa, [d-bbb])", chosen, legacy)
		}
	})
}

// requireRuntimeHostDaemonIDColumn skips cleanly when the DB is older than
// migration 984 (so tests on pre-984 schemas don't fail on missing columns).
func requireRuntimeHostDaemonIDColumn(t *testing.T) {
	t.Helper()
	requireRuntimeHostSchema(t)
	var exists bool
	if err := testPool.QueryRow(context.Background(), `
		SELECT EXISTS (
			SELECT 1 FROM information_schema.columns
			WHERE table_name = 'runtime_host' AND column_name = 'daemon_id'
		)`).Scan(&exists); err != nil {
		t.Fatalf("probe runtime_host.daemon_id: %v", err)
	}
	if !exists {
		t.Skip("migration 984 (runtime_host.daemon_id) not applied")
	}
}

func TestRuntimeHostPinnedDaemonID_FreshHostUsesDeterministicFallback(t *testing.T) {
	requireRuntimeHostDaemonIDColumn(t)
	userID := dbfx.User(t, "RH Fresh Daemon User", "rh-fresh-daemon-"+uuid.NewString()[:8]+"@example.com")
	wsID := dbfx.Workspace(t, "RH Fresh Daemon WS", "rh-fd-"+userID[:8])
	dbfx.Member(t, wsID, userID, "owner")
	t.Cleanup(func() {
		_, _ = testPool.Exec(context.Background(), `DELETE FROM runtime_host WHERE user_id = $1`, parseUUID(userID))
	})

	fake := &fakeHostDriver{}
	p := &RuntimeHostProvisioner{
		DB:         testPool,
		Queries:    testHandler.Queries,
		Driver:     fake,
		DriverName: "k8s",
		Image:      "rh-test-image",
		ServerURL:  "http://multica-server:8080",
	}
	ctx := context.Background()
	uid, wid := parseUUID(userID), parseUUID(wsID)
	if err := p.ensureHost(ctx, uid, wid, true, true); err != nil {
		t.Fatalf("ensureHost: %v", err)
	}
	if len(fake.ensureCalls) != 1 {
		t.Fatalf("ensure calls = %d, want 1", len(fake.ensureCalls))
	}
	wantDaemonID := deterministicRuntimeHostDaemonID(uid, wid)
	if got := bootstrapEnvValue(fake.ensureCalls[0], "MULTICA_DAEMON_ID"); got != wantDaemonID {
		t.Fatalf("MULTICA_DAEMON_ID = %q, want %q", got, wantDaemonID)
	}
	row, err := p.readHostRow(ctx, uid, wid)
	if err != nil || row == nil {
		t.Fatalf("readHostRow: row=%v err=%v", row, err)
	}
	if row.DaemonID != wantDaemonID || len(row.LegacyDaemonIDs) != 0 {
		t.Fatalf("stored row daemon=%q legacy=%v, want %q and empty legacy", row.DaemonID, row.LegacyDaemonIDs, wantDaemonID)
	}
}

func TestRuntimeHostPinnedDaemonID_AdoptsAndMergesOnlyHostHistory(t *testing.T) {
	requireRuntimeHostDaemonIDColumn(t)
	ctx := context.Background()

	userID := dbfx.User(t, "RH Adopt User", "rh-adopt-"+uuid.NewString()[:8]+"@example.com")
	wsID := dbfx.Workspace(t, "RH Adopt WS", "rh-ad-"+userID[:8])
	dbfx.Member(t, wsID, userID, "owner")
	uid, wid := parseUUID(userID), parseUUID(wsID)
	hostName := "multica-host-" + userID[:8] + "-" + wsID[:8]

	t.Cleanup(func() {
		_, _ = testPool.Exec(ctx, `DELETE FROM runtime_host WHERE user_id = $1`, uid)
		_, _ = testPool.Exec(ctx, `DELETE FROM agent WHERE workspace_id = $1`, wid)
		_, _ = testPool.Exec(ctx, `DELETE FROM agent_runtime WHERE workspace_id = $1`, wid)
	})

	// Three historical daemon_ids on this host (each rebuild minted one):
	// d1 oldest (2 agents + 1 task), d3 middle (1 agent), d2 newest (1 agent, online).
	d1 := uuid.NewString()
	d2 := uuid.NewString()
	d3 := uuid.NewString()
	dPC := uuid.NewString()

	mkHostRuntime := func(daemonID string, lastSeenSQL string) string {
		return dbfx.Runtime(t, "codefreeo ("+hostName+")", testutil.Cols{
			"workspace_id": wid,
			"owner_id":     uid,
			"daemon_id":    daemonID,
			"provider":     "codefreeo",
			"status":       "offline",
			"device_info":  hostName + " · 1.12.0",
			"last_seen_at": testutil.Raw(lastSeenSQL),
		})
	}
	r1 := mkHostRuntime(d1, "now() - interval '3 days'")
	r2 := mkHostRuntime(d2, "now() - interval '1 hour'")
	r3 := mkHostRuntime(d3, "now() - interval '2 days'")

	agentOver := testutil.Cols{"workspace_id": wid, "owner_id": uid}
	var hostAgents []string
	for i, rtID := range []string{r1, r1, r2, r3} {
		hostAgents = append(hostAgents, dbfx.Agent(t, fmt.Sprintf("host-agent-%d", i), rtID, agentOver))
	}
	r1Task := dbfx.Task(t, hostAgents[0], testutil.Cols{
		"runtime_id": r1,
		"status":     "completed",
	})

	// User's laptop runtime in the same workspace MUST never be adopted or merged.
	rPC := dbfx.Runtime(t, "claude (laptop)", testutil.Cols{
		"workspace_id": wid,
		"owner_id":     uid,
		"daemon_id":    dPC,
		"provider":     "codefreeo",
		"status":       "offline",
		"device_info":  "DESKTOP-LAPTOP-PC · 2.0.0",
	})
	pcAgent := dbfx.Agent(t, "pc-agent", rPC, agentOver)

	fake := &fakeHostDriver{}
	p := &RuntimeHostProvisioner{
		DB:         testPool,
		Queries:    testHandler.Queries,
		Driver:     fake,
		DriverName: "k8s",
		Image:      "rh-test-image",
		ServerURL:  "http://multica-server:8080",
	}

	// First provisioning adopts the most recently seen host daemon_id (d2) and
	// records d1/d3 (and ONLY host history, never the laptop dPC) as legacy.
	if err := p.ensureHost(ctx, uid, wid, true, true); err != nil {
		t.Fatalf("first ensureHost: %v", err)
	}
	if got := bootstrapEnvValue(fake.ensureCalls[0], "MULTICA_DAEMON_ID"); got != d2 {
		t.Fatalf("adopted MULTICA_DAEMON_ID = %q, want latest host daemon %q", got, d2)
	}
	if got := bootstrapEnvValue(fake.ensureCalls[0], "MULTICA_DAEMON_DEVICE_NAME"); got != hostName {
		t.Fatalf("MULTICA_DAEMON_DEVICE_NAME = %q, want %q", got, hostName)
	}
	row, err := p.readHostRow(ctx, uid, wid)
	if err != nil || row == nil {
		t.Fatalf("readHostRow: row=%v err=%v", row, err)
	}
	if row.DaemonID != d2 || len(row.LegacyDaemonIDs) != 2 {
		t.Fatalf("row daemon=%q legacy=%v, want d2 and 2 legacy ids", row.DaemonID, row.LegacyDaemonIDs)
	}

	// Simulate an already-bootstrapped (active) host dying, and confirm the
	// reconciler's non-force rebuild keeps the pinned daemon_id.
	if _, err := testPool.Exec(ctx, `
		UPDATE runtime_host SET status = 'active', bootstrap_expires_at = NULL, pat_id = NULL
		WHERE user_id = $1 AND workspace_id = $2`, uid, wid); err != nil {
		t.Fatalf("mark host active: %v", err)
	}
	fake.running[hostName] = false
	if err := p.ensureHost(ctx, uid, wid, false, false); err != nil {
		t.Fatalf("second ensureHost (after death): %v", err)
	}
	if got := bootstrapEnvValue(fake.ensureCalls[1], "MULTICA_DAEMON_ID"); got != d2 {
		t.Fatalf("rebuilt MULTICA_DAEMON_ID = %q, want pinned %q", got, d2)
	}

	registerWS := func(ws string, daemonID string) {
		t.Helper()
		req := newRequestAs(userID, http.MethodPost, "/api/daemon/register", map[string]any{
			"workspace_id": ws,
			"daemon_id":    daemonID,
			"device_name":  hostName,
			"runtimes": []map[string]any{
				{"name": "codefreeo", "type": "codefreeo", "version": "1.12.0", "status": "online"},
			},
		})
		testutil.Call(t, testHandler.DaemonRegister, req).Want(http.StatusOK)
	}
	register := func(daemonID string) {
		t.Helper()
		registerWS(wsID, daemonID)
	}

	// Guard: a different daemon_id registering in the same workspace (e.g. laptop)
	// must NOT trigger the host's legacy merge — old host rows stay untouched.
	register(dPC)
	var stillOnR1 int
	dbfx.QueryRow(t, `SELECT count(*) FROM agent WHERE runtime_id = $1`, parseUUID(r1)).Scan(&stillOnR1)
	if stillOnR1 != 2 {
		t.Fatalf("unrelated daemon registration merged host rows: agents on r1 = %d, want 2", stillOnR1)
	}

	// Real pinned host daemon registers WITHOUT client-supplied legacy_daemon_ids;
	// server folds d1/d3 runtime rows into d2's row (upserted in place as r2).
	register(d2)
	register(d2) // reconnect is idempotent

	var mergedRuntimeID string
	dbfx.QueryRow(t, `
		SELECT id FROM agent_runtime
		WHERE workspace_id = $1 AND daemon_id = $2 AND provider = 'codefreeo'`, wid, d2).Scan(&mergedRuntimeID)
	if mergedRuntimeID != r2 {
		t.Fatalf("merged runtime id = %s, want original r2 row %s reused", mergedRuntimeID, r2)
	}
	for i, aid := range hostAgents {
		var rtID string
		dbfx.QueryRow(t, `SELECT runtime_id FROM agent WHERE id = $1`, parseUUID(aid)).Scan(&rtID)
		if rtID != r2 {
			t.Fatalf("host agent %d runtime_id = %s, want %s (no manual rebind needed)", i, rtID, r2)
		}
	}
	var taskRT string
	dbfx.QueryRow(t, `SELECT runtime_id FROM agent_task_queue WHERE id = $1`, parseUUID(r1Task)).Scan(&taskRT)
	if taskRT != r2 {
		t.Fatalf("task runtime_id = %s, want %s", taskRT, r2)
	}
	var staleCount int
	dbfx.QueryRow(t, `SELECT count(*) FROM agent_runtime WHERE id = ANY($1::uuid[])`,
		[]string{r1, r3}).Scan(&staleCount)
	if staleCount != 0 {
		t.Fatalf("expected r1/r3 runtime rows to be deleted after merge, found %d", staleCount)
	}

	// Laptop runtime and its agent remain untouched.
	var pcRT string
	dbfx.QueryRow(t, `SELECT runtime_id FROM agent WHERE id = $1`, parseUUID(pcAgent)).Scan(&pcRT)
	if pcRT != rPC {
		t.Fatalf("laptop agent runtime changed from %s to %s", rPC, pcRT)
	}

	// Secondary workspace: the same host daemon also registers into a second
	// workspace where an old identity (d1) left a runtime row with agents on it.
	// Registering under the pinned daemon d2 in that workspace must fold it too.
	ws2 := dbfx.Workspace(t, "RH Adopt Secondary WS", "rh-ad2-"+userID[:8])
	dbfx.Member(t, ws2, userID, "owner")
	t.Cleanup(func() {
		_, _ = testPool.Exec(ctx, `DELETE FROM agent WHERE workspace_id = $1`, parseUUID(ws2))
		_, _ = testPool.Exec(ctx, `DELETE FROM agent_runtime WHERE workspace_id = $1`, parseUUID(ws2))
		_, _ = testPool.Exec(ctx, `DELETE FROM member WHERE workspace_id = $1`, parseUUID(ws2))
		_, _ = testPool.Exec(ctx, `DELETE FROM workspace WHERE id = $1`, parseUUID(ws2))
	})
	rWs2Legacy := dbfx.Runtime(t, "codefreeo (secondary legacy)", testutil.Cols{
		"workspace_id": parseUUID(ws2),
		"owner_id":     uid,
		"daemon_id":    d1,
		"provider":     "codefreeo",
		"status":       "offline",
		"device_info":  hostName + " · 1.12.0",
	})
	rWs2New := dbfx.Runtime(t, "codefreeo (secondary current)", testutil.Cols{
		"workspace_id": parseUUID(ws2),
		"owner_id":     uid,
		"daemon_id":    d2,
		"provider":     "codefreeo",
		"status":       "online",
		"device_info":  hostName + " · 1.12.0",
	})
	mika2 := dbfx.Agent(t, "secondary-host-agent", rWs2Legacy, testutil.Cols{
		"workspace_id": parseUUID(ws2), "owner_id": uid,
	})
	// Registering a DIFFERENT machine (laptop dPC) in ws2 must not merge the host's legacy row there.
	registerWS(ws2, dPC)
	registerWS(ws2, d2)

	var secondaryRT string
	dbfx.QueryRow(t, `SELECT runtime_id FROM agent WHERE id = $1`, parseUUID(mika2)).Scan(&secondaryRT)
	if secondaryRT != rWs2New {
		t.Fatalf("secondary workspace agent runtime_id = %s, want %s", secondaryRT, rWs2New)
	}
	var ws2Stale int
	dbfx.QueryRow(t, `SELECT count(*) FROM agent_runtime WHERE id = $1`, parseUUID(rWs2Legacy)).Scan(&ws2Stale)
	if ws2Stale != 0 {
		t.Fatalf("secondary workspace legacy runtime row still exists after merge")
	}
}
