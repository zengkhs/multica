package handler

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/multica-ai/multica/server/internal/srdcloud"
	"github.com/multica-ai/multica/server/internal/util/secretbox"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// withRdcloudBrowsingAPI swaps in a mock capability-open client for one test.
func withRdcloudBrowsingAPI(t *testing.T, srvURL string) {
	t.Helper()
	prev := testHandler.SrdcloudAPI
	testHandler.SrdcloudAPI = srdcloud.NewClient(srdcloud.Config{BaseURL: srvURL, Account: "acct", Secret: "sec"})
	t.Cleanup(func() { testHandler.SrdcloudAPI = prev })
}

func withRdcloudSecretBox(t *testing.T, box *secretbox.Box) {
	t.Helper()
	prev := testHandler.RdcloudSecretBox
	testHandler.RdcloudSecretBox = box
	t.Cleanup(func() { testHandler.RdcloudSecretBox = prev })
}

func seedRdcloudConnection(t *testing.T, box *secretbox.Box, ws string) string {
	t.Helper()
	sealed, err := box.Seal([]byte("tok"))
	if err != nil {
		t.Fatal(err)
	}
	conn, err := testHandler.Queries.UpsertVCSConnection(context.Background(), db.UpsertVCSConnectionParams{
		WorkspaceID:            parseUUID(ws),
		Provider:               "rdcloud",
		InstanceUrl:            "https://www.srdcloud.cn",
		AccountLogin:           "acct",
		AccessTokenEncrypted:   base64.StdEncoding.EncodeToString(sealed),
		WebhookSecretEncrypted: base64.StdEncoding.EncodeToString(sealed),
	})
	if err != nil {
		t.Fatalf("UpsertVCSConnection: %v", err)
	}
	connID := uuidToString(conn.ID)
	t.Cleanup(func() {
		_, _ = testPool.Exec(context.Background(), `DELETE FROM vcs_connection WHERE id = $1`, parseUUID(connID))
	})
	return connID
}

func rdcloudBrowseRequest(userID, ws, connID, path string) *http.Request {
	req := asUser(newRequest(http.MethodGet, "/workspaces/"+ws+"/vcs/connections/"+connID+path, nil), userID)
	return withURLParams(req, "id", ws, "connectionId", connID)
}

func TestListRdcloudProjects_UsesActingUserMembership(t *testing.T) {
	if testHandler == nil || testPool == nil || !rdcloudIdentityTable(t) || !rdcloudLifecycleColumns(t) {
		t.Skip("database not available")
	}
	box := rdcloudTestBox(t)
	withRdcloudSecretBox(t, box)
	userID := seedRdcloudIdentity(t, box, "browse-user@example.com", "98765",
		"access", "refresh", time.Now().Add(time.Hour).UTC(), time.Now().UTC())
	ws := dbfx.Workspace(t, "Browse WS", "rdcloud-browse-"+uuid.NewString()[:8])
	connID := seedRdcloudConnection(t, box, ws)

	var calls []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("account") != "acct" || r.Header.Get("authorization") == "" {
			t.Errorf("missing capability-open signature: %v", r.Header)
		}
		calls = append(calls, r.Method+" "+r.URL.Path+"?"+r.URL.RawQuery)
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/list-by-users"):
			_, _ = io.WriteString(w, `{"code":"0","data":[{"userId":"98765","userAccount":"zhangsan"}]}`)
		case strings.HasSuffix(r.URL.Path, "/list-projects-by-user"):
			if r.URL.Query().Get("userAccount") != "zhangsan" {
				t.Errorf("userAccount = %q, want zhangsan", r.URL.Query().Get("userAccount"))
			}
			_, _ = io.WriteString(w, `{"code":"0","data":[{"companyName":"智慧城市事业部","projects":[
				{"projectId":"105799","projectName":"zzzhhw","projectDisplayName":"株洲智慧环卫"}
			]}]}`)
		default:
			t.Errorf("unexpected path %q", r.URL.Path)
		}
	}))
	defer srv.Close()
	withRdcloudBrowsingAPI(t, srv.URL)

	rec := httptest.NewRecorder()
	testHandler.ListRdcloudProjects(rec, rdcloudBrowseRequest(userID, ws, connID, "/rdcloud/projects"))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body = %s", rec.Code, rec.Body.String())
	}
	var resp rdcloudProjectListResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if len(resp.Projects) != 1 || resp.Projects[0].ID != "105799" || resp.Total != 1 {
		t.Fatalf("projects = %+v", resp)
	}
	if len(calls) != 2 || !strings.Contains(calls[0], "/list-by-users") || !strings.Contains(calls[1], "/list-projects-by-user?userAccount=zhangsan") {
		t.Errorf("calls = %v", calls)
	}
}

func TestListRdcloudProjects_UnlinkedIdentityRejected(t *testing.T) {
	if testHandler == nil || testPool == nil || !rdcloudIdentityTable(t) {
		t.Skip("database not available")
	}
	userID := dbfx.User(t, "Browse No Link", "browse-nolink-"+uuid.NewString()[:8]+"@example.com")
	ws := dbfx.Workspace(t, "Browse No Link WS", "rdcloud-bnl-"+uuid.NewString()[:8])
	connID := seedRdcloudConnection(t, rdcloudTestBox(t), ws)

	rec := httptest.NewRecorder()
	testHandler.ListRdcloudProjects(rec, rdcloudBrowseRequest(userID, ws, connID, "/rdcloud/projects"))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("status = %d body = %s, want 403 for unlinked identity", rec.Code, rec.Body.String())
	}
}

func TestListRdcloudRepositories_UsesActingUserPermissions(t *testing.T) {
	if testHandler == nil || testPool == nil || !rdcloudIdentityTable(t) || !rdcloudLifecycleColumns(t) {
		t.Skip("database not available")
	}
	box := rdcloudTestBox(t)
	withRdcloudSecretBox(t, box)
	userID := seedRdcloudIdentity(t, box, "browse-repo@example.com", "98765",
		"access", "refresh", time.Now().Add(time.Hour).UTC(), time.Now().UTC())
	ws := dbfx.Workspace(t, "Browse Repo WS", "rdcloud-browserepo-"+uuid.NewString()[:8])
	connID := seedRdcloudConnection(t, box, ws)

	var gotQuery string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("account") != "acct" || r.Header.Get("authorization") == "" {
			t.Errorf("missing capability-open signature: %v", r.Header)
		}
		gotQuery = r.URL.RawQuery
		if !strings.HasSuffix(r.URL.Path, "/searchAuthRepoListByUserId") {
			t.Errorf("path = %q", r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"code":"200","data":{"dataList":[{
			"id":477819,"repositoryDisplayName":"iotc","repositoryName":"iotc","repoFullName":"zzzhhw/iotc",
			"projId":105799,"gerritClusterUrl":"https://code.srdcloud.cn/","gitType":2
		}],"dataCount":1,"pageNum":1,"pageCount":1}}`)
	}))
	defer srv.Close()
	withRdcloudBrowsingAPI(t, srv.URL)

	rec := httptest.NewRecorder()
	testHandler.ListRdcloudRepositories(rec,
		rdcloudBrowseRequest(userID, ws, connID, "/rdcloud/repositories?project_id=105799"))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body = %s", rec.Code, rec.Body.String())
	}
	var resp rdcloudRepositoryListResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if len(resp.Repositories) != 1 || resp.Repositories[0].ID != 477819 ||
		resp.Repositories[0].CloneURL != "https://code.srdcloud.cn/zzzhhw/iotc.git" {
		t.Fatalf("repositories = %+v", resp)
	}
	if gotQuery != "pageNum=1&pageSize=20&projectId=105799&userId=98765" {
		t.Errorf("query = %q", gotQuery)
	}
}

func TestListRdcloudRepositories_UnlinkedIdentityRejected(t *testing.T) {
	if testHandler == nil || testPool == nil || !rdcloudIdentityTable(t) {
		t.Skip("database not available")
	}
	userID := dbfx.User(t, "Browse Repo No Link", "browserepo-nolink-"+uuid.NewString()[:8]+"@example.com")
	ws := dbfx.Workspace(t, "Browse Repo No Link WS", "rdcloud-brnl-"+uuid.NewString()[:8])
	connID := seedRdcloudConnection(t, rdcloudTestBox(t), ws)

	rec := httptest.NewRecorder()
	testHandler.ListRdcloudRepositories(rec,
		rdcloudBrowseRequest(userID, ws, connID, "/rdcloud/repositories?project_id=105799"))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("status = %d body = %s, want 403 for unlinked identity", rec.Code, rec.Body.String())
	}
}
