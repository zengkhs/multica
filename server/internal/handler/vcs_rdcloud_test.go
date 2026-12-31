package handler

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/multica-ai/multica/server/internal/srdcloud"
	"github.com/multica-ai/multica/server/internal/util/secretbox"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// withRdcloudBrowsingAPI swaps in a mock capability-open client for one test
// and disables the MCP client so the REST fallback path is exercised
// deterministically regardless of ambient environment variables.
func withRdcloudBrowsingAPI(t *testing.T, srvURL string) {
	t.Helper()
	rdcloudBrowseCache.clear()
	prev := testHandler.SrdcloudAPI
	prevMCP := testHandler.SrdcloudMCP
	testHandler.SrdcloudAPI = srdcloud.NewClient(srdcloud.Config{BaseURL: srvURL, Account: "acct", Secret: "sec"})
	testHandler.SrdcloudMCP = srdcloud.NewMCPClient(srdcloud.MCPConfig{URL: srvURL, ClientID: "off"})
	t.Cleanup(func() {
		testHandler.SrdcloudAPI = prev
		testHandler.SrdcloudMCP = prevMCP
		rdcloudBrowseCache.clear()
	})
}

// withRdcloudMCP swaps in an MCP client pointing at the given mock server.
func withRdcloudMCP(t *testing.T, srvURL string) {
	t.Helper()
	rdcloudBrowseCache.clear()
	prevMCP := testHandler.SrdcloudMCP
	prev := testHandler.SrdcloudAPI
	testHandler.SrdcloudMCP = srdcloud.NewMCPClient(srdcloud.MCPConfig{
		URL:           srvURL,
		SigningSecret: base64.StdEncoding.EncodeToString([]byte("test-key")),
		ClientID:      "app-1",
	})
	testHandler.SrdcloudAPI = srdcloud.NewClient(srdcloud.Config{BaseURL: srvURL, Account: "acct", Secret: "sec"})
	t.Cleanup(func() {
		testHandler.SrdcloudMCP = prevMCP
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
	if len(calls) != 3 || !strings.Contains(calls[0], "/list-by-users") ||
		!strings.Contains(calls[1], "/list-projects-by-user?userAccount=zhangsan") ||
		!strings.Contains(calls[2], "/list-projects-with-subs") {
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
				{"projectId":"999999","projectName":"closed","projectDisplayName":"已关闭项目"},
				{"projectId":"62920","projectName":"noauth","projectDisplayName":"无外部账号授权项目"}
			]}]}`)
		case strings.HasSuffix(r.URL.Path, "/list-projects-with-subs"):
			_, _ = io.WriteString(w, `{"code":"0","totalDataCount":2,"pageNo":1,"data":[
				{"projectId":"44024","projectName":"zjncsybxmj","projectDisplayName":"智慧城市事业部项目集","projectStatus":"actived"},
				{"projectId":"105799","projectName":"zzzhhw","projectDisplayName":"株洲智慧环卫","projectStatus":"actived",
				 "parentProjectId":"44024","parentProjectDisplayName":"智慧城市事业部项目集"}
			]}`)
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
	if upstreamCalls != 3 {
		t.Fatalf("upstreamCalls = %d, want 3", upstreamCalls)
	}
	// Second read is served from the short TTL cache.
	second := request()
	if second.Total != 2 || upstreamCalls != 3 {
		t.Fatalf("cache miss: resp=%+v upstreamCalls=%d", second, upstreamCalls)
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
	if upstreamCalls != 10 {
		t.Fatalf("upstreamCalls = %d, want 10", upstreamCalls)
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
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/list-projects-with-subs") {
			_, _ = io.WriteString(w, `{"code":"0","totalDataCount":0,"pageNo":1,"data":[]}`)
			return
		}
		if !strings.HasSuffix(r.URL.Path, "/searchAuthRepoListByUserId") {
			t.Errorf("path = %q", r.URL.Path)
		}
		gotQuery = r.URL.RawQuery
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

func TestListRdcloudRepositories_RetriesTransientRateLimit(t *testing.T) {
	if testHandler == nil || testPool == nil || !rdcloudIdentityTable(t) || !rdcloudLifecycleColumns(t) {
		t.Skip("database not available")
	}
	box := rdcloudTestBox(t)
	withRdcloudSecretBox(t, box)
	userID := seedRdcloudIdentity(t, box, "browse-retry@example.com", "98765",
		"access", "refresh", time.Now().Add(time.Hour).UTC(), time.Now().UTC())
	ws := dbfx.Workspace(t, "Browse Retry WS", "rdcloud-retry-"+uuid.NewString()[:8])
	connID := seedRdcloudConnection(t, box, ws)

	var calls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/list-projects-with-subs") {
			_, _ = io.WriteString(w, `{"code":"0","totalDataCount":0,"pageNo":1,"data":[]}`)
			return
		}
		if strings.HasSuffix(r.URL.Path, "/searchAuthRepoListByUserId") {
			calls++
			if calls == 1 {
				w.WriteHeader(http.StatusExpectationFailed)
				_, _ = io.WriteString(w, `{"Status":417,"Detail":"{\"msg\":\"请求太频繁\",\"type\":\"apiLimit\"}"}`)
				return
			}
			_, _ = io.WriteString(w, `{"code":"200","data":{"dataList":[{"id":477819,"repoFullName":"zzzhhw/iotc","projId":105799}],"dataCount":1,"pageNum":1,"pageCount":1}}`)
			return
		}
		if !strings.HasSuffix(r.URL.Path, "/list-by-users") {
			t.Errorf("unexpected path %q", r.URL.Path)
		}
		_, _ = io.WriteString(w, `{"code":"0","data":[{"userId":"98765","userAccount":"zhangsan"}]}`)
	}))
	defer srv.Close()
	withRdcloudBrowsingAPI(t, srv.URL)

	rec := httptest.NewRecorder()
	testHandler.ListRdcloudRepositories(rec,
		rdcloudBrowseRequest(userID, ws, connID, "/rdcloud/repositories?project_id=105799"))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body = %s, want 200 after retry", rec.Code, rec.Body.String())
	}
	if calls != 2 {
		t.Fatalf("upstream calls = %d, want 2", calls)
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

func TestRdcloudProjectTreeIDs(t *testing.T) {
	active := map[string]srdcloud.Project{
		"99682":   {ID: "99682", Status: "actived"},
		"99875":   {ID: "99875", ParentID: "99682", Status: "actived"},
		"99874":   {ID: "99874", ParentID: "99682", Status: "actived"},
		"100001":  {ID: "100001", ParentID: "99875", Status: "actived"},
		"105799":  {ID: "105799", Status: "actived"},
		"cycle-a": {ID: "cycle-a", ParentID: "cycle-b"},
		"cycle-b": {ID: "cycle-b", ParentID: "cycle-a"},
	}
	if got, want := rdcloudProjectTreeIDs(active, "99682"), []string{"99682", "99874", "99875", "100001"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("tree ids = %v, want %v", got, want)
	}
	if got, want := rdcloudProjectTreeIDs(active, "105799"), []string{"105799"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("leaf ids = %v, want %v", got, want)
	}
	if got, want := rdcloudProjectTreeIDs(active, "cycle-a"), []string{"cycle-a", "cycle-b"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("cycle ids = %v, want %v", got, want)
	}
}

func TestListRdcloudRepositories_AggregatesProjectSetRepositories(t *testing.T) {
	if testHandler == nil || testPool == nil || !rdcloudIdentityTable(t) || !rdcloudLifecycleColumns(t) {
		t.Skip("database not available")
	}
	box := rdcloudTestBox(t)
	withRdcloudSecretBox(t, box)
	userID := seedRdcloudIdentity(t, box, "browse-tree@example.com", "98765",
		"access", "refresh", time.Now().Add(time.Hour).UTC(), time.Now().UTC())
	ws := dbfx.Workspace(t, "Browse Tree WS", "rdcloud-tree-"+uuid.NewString()[:8])
	connID := seedRdcloudConnection(t, box, ws)

	reposByProject := map[string]string{
		"99682":  `{"code":"200","data":{"dataList":[{"id":1,"repoFullName":"set/root","gerritClusterUrl":"https://code.srdcloud.cn/"}],"dataCount":1,"pageNum":1,"pageCount":1}}`,
		"99875":  `{"code":"200","data":{"dataList":[{"id":2,"repoFullName":"zhujian/a","gerritClusterUrl":"https://code.srdcloud.cn/"},{"id":3,"repoFullName":"zhujian/b","gerritClusterUrl":"https://code.srdcloud.cn/"}],"dataCount":2,"pageNum":1,"pageCount":1}}`,
		"99874":  `{"code":"200","data":{"dataList":[{"id":2,"repoFullName":"zhujian/a","gerritClusterUrl":"https://code.srdcloud.cn/"}],"dataCount":1,"pageNum":1,"pageCount":1}}`,
		"100001": `{"code":"200","data":{"dataList":[{"id":4,"repoFullName":"nested/c","gerritClusterUrl":"https://code.srdcloud.cn/"}],"dataCount":1,"pageNum":1,"pageCount":1}}`,
		"99687":  `{"code":"400","message":"仓库列表查询失败: 项目不存在"}`,
	}
	var calls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/list-by-users"):
			_, _ = io.WriteString(w, `{"code":"0","data":[{"userId":"98765","userAccount":"zhangsan"}]}`)
		case strings.HasSuffix(r.URL.Path, "/list-projects-with-subs"):
			_, _ = io.WriteString(w, `{"code":"0","totalDataCount":5,"pageNo":1,"data":[
				{"projectId":"99682","projectDisplayName":"智慧城市事业部项目集","projectStatus":"actived"},
				{"projectId":"99875","projectDisplayName":"住建-泛行业应用","projectStatus":"actived","parentProjectId":"99682"},
				{"projectId":"99874","projectDisplayName":"住建-城市空间服务","projectStatus":"actived","parentProjectId":"99682"},
				{"projectId":"99687","projectDisplayName":"乡村-农产品品牌运管服","projectStatus":"actived","parentProjectId":"99682"},
				{"projectId":"100001","projectDisplayName":"孙项目","projectStatus":"actived","parentProjectId":"99875"}
			]}`)
		case strings.HasSuffix(r.URL.Path, "/searchAuthRepoListByUserId"):
			body, ok := reposByProject[r.URL.Query().Get("projectId")]
			if !ok {
				t.Errorf("unexpected projectId %q", r.URL.Query().Get("projectId"))
			}
			_, _ = io.WriteString(w, body)
		default:
			t.Errorf("unexpected path %q", r.URL.Path)
		}
	}))
	defer srv.Close()
	withRdcloudBrowsingAPI(t, srv.URL)

	request := func(query string) rdcloudRepositoryListResponse {
		rec := httptest.NewRecorder()
		testHandler.ListRdcloudRepositories(rec,
			rdcloudBrowseRequest(userID, ws, connID, "/rdcloud/repositories?"+query))
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d body = %s", rec.Code, rec.Body.String())
		}
		var resp rdcloudRepositoryListResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode response: %v", err)
		}
		return resp
	}

	first := request("project_id=99682&page=1&page_size=2")
	if first.Total != 4 || first.PageCount != 2 || len(first.Repositories) != 2 {
		t.Fatalf("first page = %+v", first)
	}
	if first.Repositories[0].FullName != "nested/c" || first.Repositories[1].FullName != "set/root" {
		t.Fatalf("first page repos = %+v", first.Repositories)
	}
	second := request("project_id=99682&page=2&page_size=2")
	if second.Total != 4 || len(second.Repositories) != 2 ||
		second.Repositories[0].FullName != "zhujian/a" || second.Repositories[1].FullName != "zhujian/b" {
		t.Fatalf("second page = %+v", second)
	}
	// 1 catalog call + 5 per-project calls; the second page reuses the cache.
	if calls != 6 {
		t.Fatalf("upstream calls = %d, want 6", calls)
	}
}

func TestListRdcloudRepositories_AggregationSurfacesTransientError(t *testing.T) {
	if testHandler == nil || testPool == nil || !rdcloudIdentityTable(t) || !rdcloudLifecycleColumns(t) {
		t.Skip("database not available")
	}
	box := rdcloudTestBox(t)
	withRdcloudSecretBox(t, box)
	userID := seedRdcloudIdentity(t, box, "browse-tree-err@example.com", "98765",
		"access", "refresh", time.Now().Add(time.Hour).UTC(), time.Now().UTC())
	ws := dbfx.Workspace(t, "Browse Tree Err WS", "rdcloud-treeerr-"+uuid.NewString()[:8])
	connID := seedRdcloudConnection(t, box, ws)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/list-by-users"):
			_, _ = io.WriteString(w, `{"code":"0","data":[{"userId":"98765","userAccount":"zhangsan"}]}`)
		case strings.HasSuffix(r.URL.Path, "/list-projects-with-subs"):
			_, _ = io.WriteString(w, `{"code":"0","totalDataCount":2,"pageNo":1,"data":[
				{"projectId":"99682","projectDisplayName":"智慧城市事业部项目集","projectStatus":"actived"},
				{"projectId":"99875","projectDisplayName":"住建-泛行业应用","projectStatus":"actived","parentProjectId":"99682"}
			]}`)
		case strings.HasSuffix(r.URL.Path, "/searchAuthRepoListByUserId"):
			w.WriteHeader(http.StatusExpectationFailed)
			_, _ = io.WriteString(w, `{"Status":417,"Detail":"{\"msg\":\"请求太频繁\",\"type\":\"apiLimit\"}"}`)
		default:
			t.Errorf("unexpected path %q", r.URL.Path)
		}
	}))
	defer srv.Close()
	withRdcloudBrowsingAPI(t, srv.URL)

	rec := httptest.NewRecorder()
	testHandler.ListRdcloudRepositories(rec,
		rdcloudBrowseRequest(userID, ws, connID, "/rdcloud/repositories?project_id=99682"))
	if rec.Code != http.StatusBadGateway || !strings.Contains(rec.Body.String(), "请求太频繁 (apiLimit)") {
		t.Fatalf("status = %d body = %s, want 502 with upstream message", rec.Code, rec.Body.String())
	}
}

func writeRdcloudMCPText(w http.ResponseWriter, inner string) {
	w.Header().Set("Content-Type", "text/event-stream")
	_, _ = io.WriteString(w, "event: message\ndata: {\"jsonrpc\":\"2.0\",\"id\":1,\"result\":{\"content\":[{\"type\":\"text\",\"text\":"+
		mustJSONString(inner)+"}],\"isError\":false}}\n\n")
}

func mustJSONString(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

func TestListRdcloudRepositories_UsesMCPRepositoryList(t *testing.T) {
	if testHandler == nil || testPool == nil || !rdcloudIdentityTable(t) || !rdcloudLifecycleColumns(t) {
		t.Skip("database not available")
	}
	box := rdcloudTestBox(t)
	withRdcloudSecretBox(t, box)
	userID := seedRdcloudIdentity(t, box, "browse-mcp-repo@example.com", "98765",
		"access", "refresh", time.Now().Add(time.Hour).UTC(), time.Now().UTC())
	ws := dbfx.Workspace(t, "Browse MCP Repo WS", "rdcloud-mcprepo-"+uuid.NewString()[:8])
	connID := seedRdcloudConnection(t, box, ws)

	var tools []string
	var restCalls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			restCalls++
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"code":"0","totalDataCount":0,"pageNo":1,"data":[]}`)
			return
		}
		if r.Header.Get("X-Cf-Token") != "access" || r.Header.Get("userId") != "98765" || r.Header.Get("X-Cf-Signature") == "" {
			t.Errorf("missing MCP auth headers: %v", r.Header)
		}
		var rpc struct {
			Method string `json:"method"`
			Params struct {
				Name      string         `json:"name"`
				Arguments map[string]any `json:"arguments"`
			} `json:"params"`
		}
		if err := json.NewDecoder(r.Body).Decode(&rpc); err != nil {
			t.Errorf("decode rpc: %v", err)
		}
		tools = append(tools, rpc.Params.Name)
		switch rpc.Params.Name {
		case "list_projects":
			if r.Header.Get("mcpId") != "1036" {
				t.Errorf("list_projects mcpId = %q", r.Header.Get("mcpId"))
			}
			writeRdcloudMCPText(w, `{"projects":[
				{"projectId":"99682","projectName":"zhcszyb","projectDisplayName":"智慧城市事业部项目集","companyName":"智慧城市事业部"},
				{"projectId":"99875","projectName":"zhcszyb/zj-fhyyy","projectDisplayName":"住建-泛行业应用","companyName":"智慧城市事业部"}
			]}`)
		case "repository_list":
			if r.Header.Get("mcpId") != "21" {
				t.Errorf("repository_list mcpId = %q", r.Header.Get("mcpId"))
			}
			if rpc.Params.Arguments["projName"] != "zhcszyb" || rpc.Params.Arguments["isParentProj"] != float64(1) ||
				rpc.Params.Arguments["repositoryName"] != "es" {
				t.Errorf("repository_list args = %v", rpc.Params.Arguments)
			}
			writeRdcloudMCPText(w, `{"code":0,"msg":"成功","data":{"dataList":[
				{"repoId":476745,"repositoryDisplayName":"es-sync","repositoryName":"es-sync","repoFullName":"zhcszyb/es-sync"},
				{"repoId":467744,"repositoryDisplayName":"lbm-es","repositoryName":"lbm-es","repoFullName":"zhcszyb/zj-fhyyy/lbm-es"}
			],"dataCount":2,"pageNum":1,"pageCount":1}}`)
		default:
			t.Errorf("unexpected MCP tool %q", rpc.Params.Name)
		}
	}))
	defer srv.Close()
	withRdcloudMCP(t, srv.URL)

	rec := httptest.NewRecorder()
	testHandler.ListRdcloudRepositories(rec,
		rdcloudBrowseRequest(userID, ws, connID, "/rdcloud/repositories?project_id=99682&search=es"))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body = %s", rec.Code, rec.Body.String())
	}
	var resp rdcloudRepositoryListResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if resp.Total != 2 || len(resp.Repositories) != 2 {
		t.Fatalf("repositories = %+v", resp)
	}
	if resp.Repositories[0].CloneURL != "https://code.srdcloud.cn/zhcszyb/es-sync.git" ||
		resp.Repositories[0].ProjectID != 99682 ||
		resp.Repositories[1].CloneURL != "https://code.srdcloud.cn/zhcszyb/zj-fhyyy/lbm-es.git" ||
		resp.Repositories[1].ProjectID != 99875 ||
		resp.Repositories[1].ProjectName != "住建-泛行业应用" {
		t.Errorf("repositories = %+v", resp.Repositories)
	}
	if react := []string{"list_projects", "repository_list"}; !reflect.DeepEqual(tools, react) {
		t.Errorf("MCP tools = %v, want %v", tools, react)
	}
	if restCalls != 0 {
		t.Errorf("REST fallback calls = %d, want 0", restCalls)
	}
}

func TestListRdcloudProjects_UsesMCPListProjects(t *testing.T) {
	if testHandler == nil || testPool == nil || !rdcloudIdentityTable(t) || !rdcloudLifecycleColumns(t) {
		t.Skip("database not available")
	}
	box := rdcloudTestBox(t)
	withRdcloudSecretBox(t, box)
	userID := seedRdcloudIdentity(t, box, "browse-mcp-proj@example.com", "98765",
		"access", "refresh", time.Now().Add(time.Hour).UTC(), time.Now().UTC())
	ws := dbfx.Workspace(t, "Browse MCP Proj WS", "rdcloud-mcpproj-"+uuid.NewString()[:8])
	connID := seedRdcloudConnection(t, box, ws)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			if r.Header.Get("mcpId") != "1036" {
				t.Errorf("mcpId = %q, want 1036", r.Header.Get("mcpId"))
			}
			writeRdcloudMCPText(w, `{"projects":[
				{"projectId":"99682","projectName":"zhcszyb","projectDisplayName":"智慧城市事业部项目集"},
				{"projectId":"99875","projectName":"zhcszyb/zj-fhyyy","projectDisplayName":"住建-泛行业应用"},
				{"projectId":"104045","projectName":"SDD-LYYGF","projectDisplayName":"辽阳城市运管服项目"},
				{"projectId":"999999","projectName":"closed","projectDisplayName":"已关闭项目"}
			]}`)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/list-projects-with-subs") {
			if r.URL.Query().Get("projectStatus") != "closed" {
				t.Errorf("projectStatus = %q, want closed", r.URL.Query().Get("projectStatus"))
			}
			_, _ = io.WriteString(w, `{"code":"0","totalDataCount":1,"pageNo":1,"data":[
				{"projectId":"999999","projectName":"closed","projectDisplayName":"已关闭项目","projectStatus":"closed"}
			]}`)
			return
		}
		t.Errorf("unexpected capability-open path %q", r.URL.Path)
	}))
	defer srv.Close()
	withRdcloudMCP(t, srv.URL)

	rec := httptest.NewRecorder()
	testHandler.ListRdcloudProjects(rec, rdcloudBrowseRequest(userID, ws, connID, "/rdcloud/projects"))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body = %s", rec.Code, rec.Body.String())
	}
	var resp rdcloudProjectListResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if resp.Total != 3 || len(resp.Projects) != 3 {
		t.Fatalf("projects = %+v", resp)
	}
	var child *rdcloudProjectResponse
	seenStandalone := false
	for i := range resp.Projects {
		if resp.Projects[i].ID == "99875" {
			child = &resp.Projects[i]
		}
		if resp.Projects[i].ID == "104045" {
			seenStandalone = true
		}
		if resp.Projects[i].ID == "999999" {
			t.Errorf("closed project leaked: %+v", resp.Projects[i])
		}
	}
	if !seenStandalone {
		t.Errorf("project outside the external catalog was dropped: %+v", resp.Projects)
	}
	if child == nil || child.ParentID != "99682" || child.ParentDisplayName != "智慧城市事业部项目集" {
		t.Errorf("child = %+v", child)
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
