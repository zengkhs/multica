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
	rdcloudBrowseCache.clear()
	prev := testHandler.SrdcloudAPI
	testHandler.SrdcloudAPI = srdcloud.NewClient(srdcloud.Config{BaseURL: srvURL, Account: "acct", Secret: "sec"})
	t.Cleanup(func() {
		testHandler.SrdcloudAPI = prev
		rdcloudBrowseCache.clear()
	})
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
		case strings.HasSuffix(r.URL.Path, "/list-projects-with-subs"):
			if r.URL.Query().Get("projectStatus") != "actived" {
				t.Errorf("projectStatus = %q, want actived", r.URL.Query().Get("projectStatus"))
			}
			_, _ = io.WriteString(w, `{"code":"0","data":[
				{"projectId":"105799","projectName":"zzzhhw","projectDisplayName":"株洲智慧环卫","projectStatus":"actived"}
			]}`)
		case strings.HasSuffix(r.URL.Path, "/searchAuthRepoListByUserId"):
			if r.URL.Query().Get("userId") != "98765" || r.URL.Query().Get("projectId") != "105799" {
				t.Errorf("permission check query = %q", r.URL.RawQuery)
			}
			_, _ = io.WriteString(w, `{"code":"200","data":{"dataList":[{"id":1,"repoFullName":"zzzhhw/iotc"}],"dataCount":1}}`)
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
	if len(calls) != 4 || !strings.Contains(calls[0], "/list-by-users") ||
		!strings.Contains(calls[1], "/list-projects-by-user?userAccount=zhangsan") ||
		!strings.Contains(calls[2], "/list-projects-with-subs") ||
		!strings.Contains(calls[3], "/searchAuthRepoListByUserId") {
		t.Errorf("calls = %v", calls)
	}
}

func TestListRdcloudProjects_ActiveOnlyWithParentMetadataAndCache(t *testing.T) {
	if testHandler == nil || testPool == nil || !rdcloudIdentityTable(t) || !rdcloudLifecycleColumns(t) {
		t.Skip("database not available")
	}
	box := rdcloudTestBox(t)
	withRdcloudSecretBox(t, box)
	userID := seedRdcloudIdentity(t, box, "browse-active@example.com", "98765",
		"access", "refresh", time.Now().Add(time.Hour).UTC(), time.Now().UTC())
	ws := dbfx.Workspace(t, "Browse Active WS", "rdcloud-active-"+uuid.NewString()[:8])
	connID := seedRdcloudConnection(t, box, ws)

	var upstreamCalls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamCalls++
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/list-by-users"):
			_, _ = io.WriteString(w, `{"code":"0","data":[{"userId":"98765","userAccount":"zhangsan"}]}`)
		case strings.HasSuffix(r.URL.Path, "/list-projects-by-user"):
			_, _ = io.WriteString(w, `{"code":"0","data":[{"companyName":"智慧城市事业部","projects":[
				{"projectId":"44024","projectName":"zjncsybxmj","projectDisplayName":"智慧城市事业部项目集"},
				{"projectId":"105799","projectName":"zzzhhw","projectDisplayName":"株洲智慧环卫"},
				{"projectId":"888888","projectName":"norepo","projectDisplayName":"无代码仓库权限项目"},
				{"projectId":"999999","projectName":"closed","projectDisplayName":"已关闭项目"},
				{"projectId":"62920","projectName":"noauth","projectDisplayName":"无外部账号授权项目"}
			]}]}`)
		case strings.HasSuffix(r.URL.Path, "/list-projects-with-subs"):
			_, _ = io.WriteString(w, `{"code":"0","totalDataCount":3,"pageNo":1,"data":[
				{"projectId":"44024","projectName":"zjncsybxmj","projectDisplayName":"智慧城市事业部项目集","projectStatus":"actived"},
				{"projectId":"105799","projectName":"zzzhhw","projectDisplayName":"株洲智慧环卫","projectStatus":"actived",
				 "parentProjectId":"44024","parentProjectDisplayName":"智慧城市事业部项目集"},
				{"projectId":"888888","projectName":"norepo","projectDisplayName":"无代码仓库权限项目","projectStatus":"actived"}
			]}`)
		case strings.HasSuffix(r.URL.Path, "/searchAuthRepoListByUserId"):
			if r.URL.Query().Get("userId") != "98765" {
				t.Errorf("permission check userId = %q", r.URL.Query().Get("userId"))
			}
			if r.URL.Query().Get("projectId") == "888888" {
				_, _ = io.WriteString(w, `{"code":"200","data":{"dataList":[],"dataCount":0}}`)
				return
			}
			_, _ = io.WriteString(w, `{"code":"200","data":{"dataList":[{"id":1,"repoFullName":"zzzhhw/iotc"}],"dataCount":1}}`)
		default:
			t.Errorf("unexpected path %q", r.URL.Path)
		}
	}))
	defer srv.Close()
	withRdcloudBrowsingAPI(t, srv.URL)

	request := func() rdcloudProjectListResponse {
		rec := httptest.NewRecorder()
		testHandler.ListRdcloudProjects(rec, rdcloudBrowseRequest(userID, ws, connID, "/rdcloud/projects"))
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d body = %s", rec.Code, rec.Body.String())
		}
		var resp rdcloudProjectListResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode response: %v", err)
		}
		return resp
	}

	resp := request()
	if resp.Total != 2 || len(resp.Projects) != 2 {
		t.Fatalf("projects = %+v", resp)
	}
	if resp.Projects[0].ID != "44024" || resp.Projects[0].Status != "actived" {
		t.Errorf("parent project = %+v", resp.Projects[0])
	}
	if resp.Projects[1].ID != "105799" || resp.Projects[1].ParentID != "44024" ||
		resp.Projects[1].ParentDisplayName != "智慧城市事业部项目集" {
		t.Errorf("child project = %+v", resp.Projects[1])
	}
	if upstreamCalls != 5 {
		t.Fatalf("upstreamCalls = %d, want 5", upstreamCalls)
	}
	// Second read is served from the short TTL cache.
	second := request()
	if second.Total != 2 || upstreamCalls != 5 {
		t.Fatalf("cache miss: resp=%+v upstreamCalls=%d", second, upstreamCalls)
	}
}

func TestListRdcloudProjects_TransientPermissionErrorKeepsProject(t *testing.T) {
	if testHandler == nil || testPool == nil || !rdcloudIdentityTable(t) || !rdcloudLifecycleColumns(t) {
		t.Skip("database not available")
	}
	box := rdcloudTestBox(t)
	withRdcloudSecretBox(t, box)
	userID := seedRdcloudIdentity(t, box, "browse-transient@example.com", "98765",
		"access", "refresh", time.Now().Add(time.Hour).UTC(), time.Now().UTC())
	ws := dbfx.Workspace(t, "Browse Transient WS", "rdcloud-tr-"+uuid.NewString()[:8])
	connID := seedRdcloudConnection(t, box, ws)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/list-by-users"):
			_, _ = io.WriteString(w, `{"code":"0","data":[{"userId":"98765","userAccount":"zhangsan"}]}`)
		case strings.HasSuffix(r.URL.Path, "/list-projects-by-user"):
			_, _ = io.WriteString(w, `{"code":"0","data":[{"companyName":"智慧城市事业部","projects":[
				{"projectId":"99687","projectName":"p1","projectDisplayName":"项目一"}
			]}]}`)
		case strings.HasSuffix(r.URL.Path, "/list-projects-with-subs"):
			_, _ = io.WriteString(w, `{"code":"0","data":[
				{"projectId":"99687","projectName":"p1","projectDisplayName":"项目一","projectStatus":"actived"}
			]}`)
		case strings.HasSuffix(r.URL.Path, "/searchAuthRepoListByUserId"):
			w.WriteHeader(http.StatusForbidden)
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
	if resp.Total != 1 || len(resp.Projects) != 1 || resp.Projects[0].ID != "99687" {
		t.Fatalf("transient API error should not hide active project: %+v", resp)
	}
}

func TestListRdcloudProjects_ActiveCatalogFailureFailsClosed(t *testing.T) {
	if testHandler == nil || testPool == nil || !rdcloudIdentityTable(t) || !rdcloudLifecycleColumns(t) {
		t.Skip("database not available")
	}
	box := rdcloudTestBox(t)
	withRdcloudSecretBox(t, box)
	userID := seedRdcloudIdentity(t, box, "browse-failclosed@example.com", "98765",
		"access", "refresh", time.Now().Add(time.Hour).UTC(), time.Now().UTC())
	ws := dbfx.Workspace(t, "Browse FailClosed WS", "rdcloud-fc-"+uuid.NewString()[:8])
	connID := seedRdcloudConnection(t, box, ws)

	var upstreamCalls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamCalls++
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/list-by-users"):
			_, _ = io.WriteString(w, `{"code":"0","data":[{"userId":"98765","userAccount":"zhangsan"}]}`)
		case strings.HasSuffix(r.URL.Path, "/list-projects-by-user"):
			_, _ = io.WriteString(w, `{"code":"0","data":[{"companyName":"智慧城市事业部","projects":[
				{"projectId":"999999","projectName":"closed","projectDisplayName":"已关闭项目"}
			]}]}`)
		case strings.HasSuffix(r.URL.Path, "/list-projects-with-subs"):
			_, _ = io.WriteString(w, `{"code":"403","msg":"project center unauthorized"}`)
		default:
			t.Errorf("unexpected path %q", r.URL.Path)
		}
	}))
	defer srv.Close()
	withRdcloudBrowsingAPI(t, srv.URL)

	rec := httptest.NewRecorder()
	testHandler.ListRdcloudProjects(rec, rdcloudBrowseRequest(userID, ws, connID, "/rdcloud/projects"))
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("status = %d body = %s, want 502", rec.Code, rec.Body.String())
	}
	// Errors must not be cached; a retry hits upstream again.
	testHandler.ListRdcloudProjects(httptest.NewRecorder(), rdcloudBrowseRequest(userID, ws, connID, "/rdcloud/projects"))
	if upstreamCalls != 6 {
		t.Fatalf("upstreamCalls = %d, want 6", upstreamCalls)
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

func TestBuildRdcloudProjectResponse_ActiveIntersection(t *testing.T) {
	membership := []srdcloud.Project{
		{ID: "44024", Name: "zjncsybxmj", DisplayName: "智慧城市事业部项目集"},
		{ID: "105799", Name: "zzzhhw", DisplayName: "株洲智慧环卫"},
		{ID: "999999", Name: "closed", DisplayName: "已关闭项目"},
		{ID: "62920", Name: "noauth", DisplayName: "无外部账号授权项目"},
	}
	active := map[string]srdcloud.Project{
		"44024":  {ID: "44024", Status: "actived", DisplayName: "智慧城市事业部项目集"},
		"105799": {ID: "105799", Status: "actived", DisplayName: "株洲智慧环卫", ParentID: "44024", ParentDisplayName: "智慧城市事业部项目集"},
		"999999": {ID: "999999", Status: "closed", DisplayName: "已关闭项目"},
		"888888": {ID: "888888", Status: "actived", DisplayName: "仅外部账号可见项目"},
	}
	out := buildRdcloudProjectResponse(membership, active)
	if out.Total != 2 || len(out.Projects) != 2 {
		t.Fatalf("projects = %+v", out)
	}
	if out.Projects[0].ID != "44024" || out.Projects[0].Status != "actived" {
		t.Errorf("parent = %+v", out.Projects[0])
	}
	if out.Projects[1].ID != "105799" || out.Projects[1].ParentID != "44024" ||
		out.Projects[1].ParentDisplayName != "智慧城市事业部项目集" {
		t.Errorf("child = %+v", out.Projects[1])
	}
}

func TestBuildRdcloudProjectResponse_ExcludesUnknownAndClosedProjects(t *testing.T) {
	membership := []srdcloud.Project{
		{ID: "105799", DisplayName: "株洲智慧环卫"},
		{ID: "999999", DisplayName: "已关闭项目"},
		{ID: "62920", DisplayName: "无外部账号授权项目"},
	}
	active := map[string]srdcloud.Project{
		"105799": {ID: "105799", Status: "actived", DisplayName: "株洲智慧环卫"},
		"999999": {ID: "999999", Status: "closed", DisplayName: "已关闭项目"},
	}
	out := buildRdcloudProjectResponse(membership, active)
	if out.Total != 1 || len(out.Projects) != 1 || out.Projects[0].ID != "105799" {
		t.Fatalf("projects = %+v", out)
	}
}

func TestRdcloudBrowseCache_TTL(t *testing.T) {
	cache := newRdcloudBrowseTTLCache()
	cache.set("k", "v", 20*time.Millisecond)
	if got, ok := cache.get("k"); !ok || got != "v" {
		t.Fatalf("get = %v, %v", got, ok)
	}
	time.Sleep(30 * time.Millisecond)
	if _, ok := cache.get("k"); ok {
		t.Fatal("expired entry should not be returned")
	}
}
