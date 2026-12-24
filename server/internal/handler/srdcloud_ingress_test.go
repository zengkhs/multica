package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/multica-ai/multica/server/internal/integrations/vcs"
	"github.com/multica-ai/multica/server/internal/testutil"
	"github.com/multica-ai/multica/server/pkg/db/generated"
)

func TestSrdcloudRepoIdentity(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		ev   vcs.CloudEvent
		want string
	}{
		{
			name: "cdc after.code",
			raw:  `{"data":{"op":"c","sourceTable":"dim_srd_project","after":{"code":"Pro111718/pro1181802"}}}`,
			want: "Pro111718/pro1181802",
		},
		{
			name: "cdc after.project",
			raw:  `{"data":{"after":{"project":"grp/repo-x"}}}`,
			want: "grp/repo-x",
		},
		{
			name: "ref-updated project",
			raw:  `{"data":{"refupdate":{"project":"pThroughTest/spThroughTest02/ruby2","refname":"refs/heads/master"}}}`,
			want: "pThroughTest/spThroughTest02/ruby2",
		},
		{
			name: "flat repoFullName",
			raw:  `{"data":{"repoFullName":"team/flat-repo"}}`,
			want: "team/flat-repo",
		},
		{
			name: "normalized MR fallback",
			raw:  `{"data":{}}`,
			ev:   vcs.CloudEvent{PullRequest: &vcs.PullRequestEvent{RepoOwner: "org", RepoName: "mr-repo"}},
			want: "org/mr-repo",
		},
		{
			name: "no repo",
			raw:  `{"data":{"op":"c","after":{"id":1}}}`,
			want: "",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := srdcloudRepoIdentity(json.RawMessage(tc.raw), tc.ev)
			if got != tc.want {
				t.Errorf("identity = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestRepoKeyMatches(t *testing.T) {
	cases := []struct {
		key  string
		url  string
		want bool
	}{
		{"Pro111718/pro1181802", "https://code.srdcloud.cn/Pro111718/pro1181802.git", true},
		{"pro111718/pro1181802", "https://code.srdcloud.cn/group/pro111718/pro1181802.git", true},
		{"org/mr-repo", "https://code.srdcloud.cn/org/mr-repo.git", true},
		{"pThroughTest/spThroughTest02/ruby2", "https://code.srdcloud.cn/pThroughTest/spThroughTest02/ruby2.git", true},
		{"other/repo", "https://code.srdcloud.cn/org/mr-repo.git", false},
		{"", "https://code.srdcloud.cn/org/mr-repo.git", false},
		{"org/mr-repo", "", false},
	}
	for _, tc := range cases {
		if got := repoKeyMatches(tc.key, tc.url); got != tc.want {
			t.Errorf("repoKeyMatches(%q, %q) = %v, want %v", tc.key, tc.url, got, tc.want)
		}
	}
}

func TestRouteSrdcloudIngressEvents(t *testing.T) {
	targetA := srdcloudIngressTarget{
		Conn:  db.VcsConnection{ID: pgtype.UUID{Bytes: uuid.MustParse("11111111-1111-1111-1111-111111111111"), Valid: true}},
		Repos: []RepoData{{URL: "https://code.srdcloud.cn/Pro111718/pro1181802.git"}},
	}
	targetB := srdcloudIngressTarget{
		Conn:  db.VcsConnection{ID: pgtype.UUID{Bytes: uuid.MustParse("22222222-2222-2222-2222-222222222222"), Valid: true}},
		Repos: []RepoData{{URL: "https://code.srdcloud.cn/team/other.git"}},
	}
	targets := []srdcloudIngressTarget{targetA, targetB}

	events := []json.RawMessage{
		json.RawMessage(`{"data":{"after":{"code":"Pro111718/pro1181802"}}}`),
		json.RawMessage(`{"data":{"repoFullName":"team/other"}}`),
		json.RawMessage(`{"data":{"after":{"id":1}}}`),
	}
	normalized := []vcs.CloudEvent{{}, {}, {}}

	routes := routeSrdcloudIngressEvents(targets, "", "", events, normalized)
	if len(routes[0]) != 1 || uuidToString(routes[0][0].Conn.ID) != "11111111-1111-1111-1111-111111111111" {
		t.Errorf("event 0 routes = %+v, want target A", routes[0])
	}
	if len(routes[1]) != 1 || uuidToString(routes[1][0].Conn.ID) != "22222222-2222-2222-2222-222222222222" {
		t.Errorf("event 1 routes = %+v, want target B", routes[1])
	}
	if len(routes[2]) != 0 {
		t.Errorf("event 2 (no repo) routes = %+v, want none", routes[2])
	}

	pinned := routeSrdcloudIngressEvents(targets, "", "22222222-2222-2222-2222-222222222222", events, normalized)
	for i := range events {
		if len(pinned[i]) != 1 || uuidToString(pinned[i][0].Conn.ID) != "22222222-2222-2222-2222-222222222222" {
			t.Errorf("pinned event %d routes = %+v, want target B", i, pinned[i])
		}
	}
}

// postSrdcloudGlobalIngress POSTs a CloudEvents batch to the shared
// subscription ingress.
func postSrdcloudGlobalIngress(t *testing.T, targetURL string, body []byte) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, targetURL, bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/cloudevents-batch+json")
	w := httptest.NewRecorder()
	testHandler.HandleSrdcloudGlobalIngress(w, req)
	return w
}

// The empty batch is the subscription-creation probe and must return 200
// without querying the database.
func TestSrdcloudGlobalIngress_EmptyBatchProbe(t *testing.T) {
	w := postSrdcloudGlobalIngress(t, "/api/webhooks/srdcloud/ingress", []byte(`[]`))
	resp := decodeSrdcloudResponse(t, w)
	if resp["status"] != "accepted" || resp["accepted"] != float64(0) {
		t.Fatalf("probe response = %#v", resp)
	}
}

func TestSrdcloudGlobalIngress_RejectsNonArrayBody(t *testing.T) {
	w := postSrdcloudGlobalIngress(t, "/api/webhooks/srdcloud/ingress", []byte(`{"specversion":"1.0"}`))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want %d", w.Code, http.StatusBadRequest)
	}
}

func TestSrdcloudGlobalIngress_RejectsOversizedBatch(t *testing.T) {
	batch := make([]map[string]any, maxSrdcloudBatchEvents+1)
	for i := range batch {
		batch[i] = srdcloudEvent(fmt.Sprintf("id-%d", i), "srdcloud", "code.notify.mr")
	}
	w := postSrdcloudGlobalIngress(t, "/api/webhooks/srdcloud/ingress", mustMarshal(t, batch))
	if w.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("status = %d, want %d", w.Code, http.StatusRequestEntityTooLarge)
	}
}

// End-to-end: a single shared subscription delivers an MR event for one
// project; the ingress routes it to the connection whose workspace has that
// repository configured and mirrors the PR row.
func TestSrdcloudGlobalIngress_RoutesByRepo(t *testing.T) {
	ctx := context.Background()
	wsID := dbfx.Workspace(t, "Srdcloud Ingress Route", "srdcloud-ingress-route", testutil.Cols{
		"repos": testutil.Raw(`'[{"url":"https://code.srdcloud.cn/Pro111718/pro1181802.git"}]'::jsonb`),
	})

	var connID string
	if err := testPool.QueryRow(ctx, `
		INSERT INTO vcs_connection (workspace_id, provider, instance_url, account_login,
		                            access_token_encrypted, webhook_secret_encrypted)
		VALUES ($1, 'rdcloud', 'https://code.srdcloud.cn', 'rdcloud-user', '', '')
		RETURNING id
	`, wsID).Scan(&connID); err != nil {
		if err.Error() != "" && containsAny(err.Error(), "vcs_connection_provider_check", "git_username") {
			t.Skipf("test database schema predates rdcloud vcs_connection migration: %v", err)
		}
		t.Fatalf("insert rdcloud connection: %v", err)
	}
	t.Cleanup(func() {
		_, _ = testPool.Exec(context.Background(), `DELETE FROM vcs_connection WHERE id = $1`, connID)
	})

	event := []map[string]any{{
		"specversion": "1.0",
		"id":          "evt-route-1",
		"source":      "srdcloud",
		"type":        "code.notify.merge-request",
		"time":        "2026-12-22T10:00:00Z",
		"data": map[string]any{
			"op":          "c",
			"sourceTable": "dim_srd_merge_request",
			"after": map[string]any{
				"code":               "Pro111718/pro1181802",
				"mergeId":            42,
				"repoFullName":       "Pro111718/pro1181802",
				"title":              "Routed MR",
				"sourceBranch":       "feat/x",
				"targetBranchName":   "master",
				"createUserName":     "alice",
				"mergeRequestStatus": 1,
				"createTime":         "2026-12-22 10:00:00",
				"updateTime":         "2026-12-22 10:00:00",
			},
		},
	}}
	w := postSrdcloudGlobalIngress(t, "/api/webhooks/srdcloud/ingress", mustMarshal(t, event))
	resp := decodeSrdcloudResponse(t, w)
	if resp["accepted"] != float64(1) {
		t.Fatalf("routing response = %#v, want accepted=1", resp)
	}

	var title string
	if err := testPool.QueryRow(ctx, `
		SELECT title FROM vcs_pull_request
		WHERE connection_id = $1::uuid AND pr_number = 42
	`, connID).Scan(&title); err != nil {
		t.Fatalf("mirrored PR row not found: %v", err)
	}
	if title != "Routed MR" {
		t.Fatalf("mirrored PR title = %q, want %q", title, "Routed MR")
	}
}

func TestSrdcloudIngressDeliveryInput(t *testing.T) {
	trg := srdcloudIngressAutopilotTrigger{
		ID:                   pgtype.UUID{Bytes: uuid.MustParse("11111111-1111-1111-1111-111111111111"), Valid: true},
		AutopilotID:          pgtype.UUID{Bytes: uuid.MustParse("22222222-2222-2222-2222-222222222222"), Valid: true},
		AutopilotWorkspaceID: pgtype.UUID{Bytes: uuid.MustParse("33333333-3333-3333-3333-333333333333"), Valid: true},
	}
	raw := json.RawMessage(`{"specversion":"1.0","id":"evt-1","source":"dimSrdProjectInfo","type":"dbz.data.sync","data":{"op":"c"}}`)
	got := srdcloudIngressDeliveryInput(
		trg,
		vcs.CloudEvent{ID: "evt-1", Source: "dimSrdProjectInfo", Type: "dbz.data.sync"},
		raw,
		"application/cloudevents-batch+json",
		[]byte(`{}`),
	)
	if uuidToString(got.WorkspaceID) != "33333333-3333-3333-3333-333333333333" ||
		uuidToString(got.AutopilotID) != "22222222-2222-2222-2222-222222222222" ||
		uuidToString(got.TriggerID) != "11111111-1111-1111-1111-111111111111" {
		t.Fatalf("target ids = %+v", got)
	}
	if got.Provider != "srdcloud" || got.Event != "dbz.data.sync" ||
		got.DedupeKey != "dimSrdProjectInfo|evt-1" || got.DedupeSource != "cloudevents-source-id" ||
		got.SignatureStatus != sigStatusNotRequired || got.ContentType != "application/cloudevents-batch+json" ||
		string(got.RawBody) != string(raw) {
		t.Fatalf("delivery input = %+v", got)
	}
}

// One shared subscription must fan out to active srdcloud autopilot triggers
// even when the event carries no repository for VCS mirroring, and retries of
// the same CloudEvent must dedupe per trigger.
func TestSrdcloudGlobalIngress_FansOutToAutopilotTriggers(t *testing.T) {
	ctx := context.Background()
	wsID := dbfx.Workspace(t, "Srdcloud Ingress Autopilot", "srdcloud-ingress-autopilot", nil)
	agentID := dbfx.Agent(t, "Srdcloud Ingress Agent", testRuntimeID, testutil.Cols{"workspace_id": wsID})
	apID := dbfx.Insert(t, "autopilot", testutil.Cols{
		"workspace_id":    wsID,
		"title":           "Srdcloud Ingress Autopilot",
		"assignee_type":   "agent",
		"assignee_id":     agentID,
		"status":          "active",
		"execution_mode":  "run_only",
		"created_by_type": "member",
		"created_by_id":   testUserID,
	})
	triggerID := dbfx.Insert(t, "autopilot_trigger", testutil.Cols{
		"autopilot_id":  apID,
		"kind":          "webhook",
		"enabled":       true,
		"provider":      "srdcloud",
		"event_filters": testutil.Raw(`'[{"event":"dbz.data.sync"}]'::jsonb`),
	})
	t.Cleanup(func() {
		_, _ = testPool.Exec(context.Background(), `DELETE FROM autopilot_trigger WHERE id = $1`, triggerID)
		_, _ = testPool.Exec(context.Background(), `DELETE FROM autopilot WHERE id = $1`, apID)
	})

	batch := []map[string]any{{
		"specversion": "1.0",
		"id":          "evt-fanout-1",
		"source":      "dimSrdProjectInfo",
		"type":        "dbz.data.sync",
		"data":        map[string]any{"op": "c", "after": map[string]any{"id": 1}},
	}}
	body := mustMarshal(t, batch)
	for attempt := 1; attempt <= 2; attempt++ {
		w := postSrdcloudGlobalIngress(t, "/api/webhooks/srdcloud/ingress", body)
		if w.Code != http.StatusOK {
			t.Fatalf("attempt %d status = %d, body = %s", attempt, w.Code, w.Body.String())
		}
		resp := decodeSrdcloudResponse(t, w)
		if resp["autopilot_deliveries"] != float64(1) {
			t.Fatalf("attempt %d response = %#v, want autopilot_deliveries=1", attempt, resp)
		}
	}

	var deliveries int
	var dedupeKey, event string
	if err := testPool.QueryRow(ctx, `
		SELECT count(*), min(dedupe_key), min(event)
		FROM webhook_delivery
		WHERE trigger_id = $1::uuid
	`, triggerID).Scan(&deliveries, &dedupeKey, &event); err != nil {
		t.Fatalf("query deliveries: %v", err)
	}
	if deliveries != 1 || dedupeKey != "dimSrdProjectInfo|evt-fanout-1" || event != "dbz.data.sync" {
		t.Fatalf("deliveries = %d, dedupe_key = %q, event = %q", deliveries, dedupeKey, event)
	}
}

func containsAny(s string, subs ...string) bool {
	for _, sub := range subs {
		if bytes.Contains([]byte(s), []byte(sub)) {
			return true
		}
	}
	return false
}
