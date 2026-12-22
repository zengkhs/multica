package handler

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/multica-ai/multica/server/internal/srdcloud"
)

// withRdcloudWriteAPI swaps in a mock capability-open client for one test.
func withRdcloudWriteAPI(t *testing.T, srvURL string) {
	t.Helper()
	prev := testHandler.SrdcloudAPI
	testHandler.SrdcloudAPI = srdcloud.NewClient(srdcloud.Config{BaseURL: srvURL, Account: "acct", Secret: "sec"})
	t.Cleanup(func() { testHandler.SrdcloudAPI = prev })
}

func TestCreateRdcloudMergeRequest_AttributesActingUser(t *testing.T) {
	box := rdcloudTestBox(t)
	userID := seedRdcloudIdentity(t, box, "write-user@example.com", "98765",
		"access", "refresh", time.Now().Add(time.Hour).UTC(), time.Now().UTC())
	ws := dbfx.Workspace(t, "Write WS", "rdcloud-write-"+uuid.NewString()[:8])
	dbfx.Member(t, ws, userID, "owner")

	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		if r.Header.Get("account") != "acct" || r.Header.Get("authorization") == "" {
			t.Errorf("missing capability-open signature: %v", r.Header)
		}
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/searchAuthBranchList"):
			_, _ = io.WriteString(w, `{"code":"200","data":{"dataList":[
				{"branchId":10,"name":"agent/issue-1"},{"branchId":20,"name":"main"}],"pageCount":1}}`)
		case strings.HasSuffix(r.URL.Path, "/addCodeMerge"):
			_, _ = io.WriteString(w, `{"code":"200","data":{"mergeId":777}}`)
		default:
			t.Errorf("unexpected path %q", r.URL.Path)
		}
	}))
	defer srv.Close()
	withRdcloudWriteAPI(t, srv.URL)

	body := map[string]any{
		"repo_id": 477819, "source_branch": "agent/issue-1", "target_branch": "main", "title": "MUL-1: do thing",
	}
	req := asUser(newRequest(http.MethodPost, "/workspaces/"+ws+"/vcs/rdcloud/merge-requests", body), userID)
	req = withURLParam(req, "id", ws)
	rec := httptest.NewRecorder()
	testHandler.CreateRdcloudMergeRequest(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body = %s", rec.Code, rec.Body.String())
	}
	var resp struct {
		MergeID int64 `json:"merge_id"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil || resp.MergeID != 777 {
		t.Fatalf("resp = %s err = %v", rec.Body.String(), err)
	}
	if gotBody["userId"] != float64(98765) {
		t.Errorf("userId in write body = %v, want 98765 (rdcloud business id)", gotBody["userId"])
	}
	if gotBody["resourceBranchId"] != float64(10) || gotBody["targetBranchId"] != float64(20) {
		t.Errorf("branch ids = %+v", gotBody)
	}
}

func TestCreateRdcloudMergeRequest_UnlinkedIdentityRejected(t *testing.T) {
	userID := dbfx.User(t, "No Link User", "nolink-"+uuid.NewString()[:8]+"@example.com")
	ws := dbfx.Workspace(t, "No Link WS", "rdcloud-nolink-"+uuid.NewString()[:8])
	dbfx.Member(t, ws, userID, "owner")

	body := map[string]any{"repo_id": 1, "source_branch": "a", "target_branch": "b", "title": "x"}
	req := asUser(newRequest(http.MethodPost, "/workspaces/"+ws+"/vcs/rdcloud/merge-requests", body), userID)
	req = withURLParam(req, "id", ws)
	rec := httptest.NewRecorder()
	testHandler.CreateRdcloudMergeRequest(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("status = %d body = %s, want 403 for unlinked identity", rec.Code, rec.Body.String())
	}
}

func TestAddRdcloudMergeRequestComment_UsesRobotAttribution(t *testing.T) {
	box := rdcloudTestBox(t)
	userID := seedRdcloudIdentity(t, box, "comment-user@example.com", "42",
		"access", "refresh", time.Now().Add(time.Hour).UTC(), time.Now().UTC())
	ws := dbfx.Workspace(t, "Comment WS", "rdcloud-comment-"+uuid.NewString()[:8])
	dbfx.Member(t, ws, userID, "owner")

	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"code":"200","data":{"commentId":55}}`)
	}))
	defer srv.Close()
	withRdcloudWriteAPI(t, srv.URL)

	body := map[string]any{
		"merge_id": 777, "repo_full_name": "a/b", "branch_name": "agent/issue-1",
		"comment": "done", "robot": true, "robot_name": "Multica Agent",
	}
	req := asUser(newRequest(http.MethodPost, "/workspaces/"+ws+"/vcs/rdcloud/merge-requests/777/comments", body), userID)
	req = withURLParam(req, "id", ws)
	rec := httptest.NewRecorder()
	testHandler.AddRdcloudMergeRequestComment(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body = %s", rec.Code, rec.Body.String())
	}
	if gotBody["userId"] != float64(42) || gotBody["robotComment"] != float64(1) || gotBody["robotName"] != "Multica Agent" {
		t.Errorf("comment body = %+v", gotBody)
	}
}
