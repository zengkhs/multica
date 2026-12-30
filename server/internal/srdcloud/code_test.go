package srdcloud

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func TestListProjects(t *testing.T) {
	var gotPath, gotQuery, gotAccount string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotQuery = r.URL.RawQuery
		gotAccount = r.Header.Get("account")
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"code":"0","message":"","totalDataCount":2,"pageNo":1,"data":[
			{"projectId":"105799","projectName":"zzzhhw","projectDisplayName":"株洲智慧环卫","companyName":"智慧城市事业部"},
			{"projectId":"105800","projectName":"other","projectDisplayName":"另一个项目"}
		]}`)
	}))
	defer srv.Close()

	c := NewClient(Config{BaseURL: srv.URL, Account: "acct", Secret: "sec"})
	page, err := c.ListProjects(context.Background(), 1, 20)
	if err != nil {
		t.Fatalf("ListProjects: %v", err)
	}
	if gotPath != "/api/usercenterbackend/srdefadmin/v1/list-projects-by-project" {
		t.Errorf("path = %q", gotPath)
	}
	if gotQuery != "pageDataCount=20&pageNum=1" {
		t.Errorf("query = %q", gotQuery)
	}
	if gotAccount != "acct" {
		t.Errorf("account header = %q", gotAccount)
	}
	if page.Total != 2 || page.Page != 1 || len(page.Items) != 2 {
		t.Fatalf("page = %+v", page)
	}
	if page.Items[0].ID != "105799" || page.Items[0].DisplayName != "株洲智慧环卫" || page.Items[0].CompanyName != "智慧城市事业部" {
		t.Errorf("first project = %+v", page.Items[0])
	}
}

func TestListActiveProjectsWithSubs(t *testing.T) {
	var gotPath, gotQuery string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotQuery = r.URL.Path, r.URL.RawQuery
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"code":"0","message":"","totalDataCount":3,"pageNo":1,"data":[
			{"projectId":"44024","projectName":"zjncsybxmj","projectDisplayName":"智慧城市事业部项目集","projectStatus":"actived",
			 "subs":[{"projectId":"105799","projectName":"zzzhhw","projectDisplayName":"株洲智慧环卫","projectStatus":"actived"}]},
			{"projectId":"105800","projectName":"child","projectDisplayName":"子项目","projectStatus":"actived",
			 "parentProjectId":"44024","parentProjectName":"zjncsybxmj","parentProjectDisplayName":"智慧城市事业部项目集"}
		]}`)
	}))
	defer srv.Close()

	c := NewClient(Config{BaseURL: srv.URL, Account: "acct", Secret: "sec"})
	page, err := c.ListActiveProjectsWithSubs(context.Background(), "智慧", "actived", 2, 20)
	if err != nil {
		t.Fatalf("ListActiveProjectsWithSubs: %v", err)
	}
	if gotPath != "/api/usercenterbackend/srdefadmin/v1/list-projects-with-subs" {
		t.Errorf("path = %q", gotPath)
	}
	if !strings.Contains(gotQuery, "pageNum=2") || !strings.Contains(gotQuery, "pageDataCount=20") ||
		!strings.Contains(gotQuery, "projectStatus=actived") || !strings.Contains(gotQuery, "projectDisplayName=") {
		t.Errorf("query = %q", gotQuery)
	}
	if page.Total != 3 || page.Page != 1 || len(page.Items) != 3 {
		t.Fatalf("page = %+v", page)
	}
	if page.Items[1].ID != "105799" || page.Items[1].ParentID != "44024" || page.Items[1].ParentDisplayName != "智慧城市事业部项目集" {
		t.Errorf("flattened sub = %+v", page.Items[1])
	}
	if _, err := c.ListActiveProjectsWithSubs(context.Background(), "", "", 1, 100); err != nil {
		t.Fatalf("pageSize over 50 should be capped: %v", err)
	}
	if !strings.Contains(gotQuery, "pageDataCount=50") {
		t.Errorf("pageSize cap query = %q", gotQuery)
	}
}

func TestListRepositories(t *testing.T) {
	var gotQuery string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotQuery = r.URL.RawQuery
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"code":"200","data":{"dataList":[{
			"id":477819,"repositoryDisplayName":"iotc","repositoryName":"iotc","repoFullName":"zzzhhw/iotc",
			"projId":105799,"projDisplayName":"株洲智慧环卫","comment":"zzzhhw株洲智慧环卫",
			"gerritClusterUrl":"https://code.srdcloud.cn/","gitType":2
		}],"dataCount":1,"pageNum":1,"pageCount":1}}`)
	}))
	defer srv.Close()

	c := NewClient(Config{BaseURL: srv.URL, Account: "acct", Secret: "sec"})
	page, err := c.ListRepositories(context.Background(), "105799", 1, 20, "iotc")
	if err != nil {
		t.Fatalf("ListRepositories: %v", err)
	}
	if gotQuery != "pageNum=1&pageSize=20&projectId=105799&searchRepoName=iotc" {
		t.Errorf("query = %q", gotQuery)
	}
	if page.Total != 1 || page.PageCount != 1 || len(page.Items) != 1 {
		t.Fatalf("page = %+v", page)
	}
	repo := page.Items[0]
	if repo.ID != 477819 || repo.FullName != "zzzhhw/iotc" || repo.Description != "zzzhhw株洲智慧环卫" {
		t.Errorf("repo = %+v", repo)
	}
	if got, want := repo.CloneURL(), "https://code.srdcloud.cn/zzzhhw/iotc.git"; got != want {
		t.Errorf("CloneURL = %q, want %q", got, want)
	}
	if _, err := c.ListRepositories(context.Background(), "", 1, 20, ""); err == nil {
		t.Error("empty project id should fail")
	}
}

func TestResolveUserAccount(t *testing.T) {
	var gotMethod, gotPath string
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod, gotPath = r.Method, r.URL.Path
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"code":"0","data":[
			{"userId":"0","userAccount":"","failReason":"not found"},
			{"userId":"98765","userAccount":"zhangsan","userName":"张三"}
		]}`)
	}))
	defer srv.Close()

	c := NewClient(Config{BaseURL: srv.URL, Account: "acct", Secret: "sec"})
	account, err := c.ResolveUserAccount(context.Background(), "98765")
	if err != nil {
		t.Fatalf("ResolveUserAccount: %v", err)
	}
	if gotMethod != http.MethodPost || gotPath != "/api/usercenterbackend/srdefadmin/v1/list-by-users" {
		t.Errorf("request = %s %s", gotMethod, gotPath)
	}
	data, _ := gotBody["data"].([]any)
	if len(data) != 1 {
		t.Fatalf("request body = %+v", gotBody)
	}
	if row, _ := data[0].(map[string]any); row["userId"] != "98765" {
		t.Errorf("request row = %+v", row)
	}
	if account != "zhangsan" {
		t.Errorf("account = %q, want zhangsan", account)
	}
	if _, err := c.ResolveUserAccount(context.Background(), ""); err == nil {
		t.Error("empty user id should fail")
	}
}

func TestListUserProjects(t *testing.T) {
	var gotPath, gotQuery string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotQuery = r.URL.Path, r.URL.RawQuery
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"code":"0","data":[
			{"companyName":"智慧城市事业部","companyId":"7","projects":[
				{"projectId":"105799","projectName":"zzzhhw","projectDisplayName":"株洲智慧环卫","projectRole":"member"}
			]},
			{"companyName":"另一部门","companyId":"8","projects":[
				{"projectId":"105800","projectName":"other","projectDisplayName":"其他项目","companyName":"覆盖公司"}
			]}
		]}`)
	}))
	defer srv.Close()

	c := NewClient(Config{BaseURL: srv.URL, Account: "acct", Secret: "sec"})
	projects, err := c.ListUserProjects(context.Background(), "zhangsan")
	if err != nil {
		t.Fatalf("ListUserProjects: %v", err)
	}
	if gotPath != "/api/usercenterbackend/srdefadmin/v1/list-projects-by-user" || gotQuery != "userAccount=zhangsan" {
		t.Errorf("request = %s?%s", gotPath, gotQuery)
	}
	if len(projects) != 2 {
		t.Fatalf("projects = %+v", projects)
	}
	if projects[0].ID != "105799" || projects[0].CompanyName != "智慧城市事业部" {
		t.Errorf("first project = %+v", projects[0])
	}
	if projects[1].CompanyName != "覆盖公司" {
		t.Errorf("company name should not be overwritten: %+v", projects[1])
	}
	if _, err := c.ListUserProjects(context.Background(), ""); err == nil {
		t.Error("empty user account should fail")
	}
}

func TestListUserRepositories(t *testing.T) {
	var gotPath, gotQuery string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotQuery = r.URL.Path, r.URL.RawQuery
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"code":"200","data":{"dataList":[{
			"id":477819,"repositoryDisplayName":"iotc","repositoryName":"iotc","repoFullName":"zzzhhw/iotc",
			"projId":105799,"gerritClusterUrl":"https://code.srdcloud.cn/","gitType":2
		}],"dataCount":1,"pageNum":1,"pageCount":1}}`)
	}))
	defer srv.Close()

	c := NewClient(Config{BaseURL: srv.URL, Account: "acct", Secret: "sec"})
	page, err := c.ListUserRepositories(context.Background(), "105799", "98765", 1, 20, "iotc")
	if err != nil {
		t.Fatalf("ListUserRepositories: %v", err)
	}
	if gotPath != "/api/codebackend/codeoutward/srdcode/v2/searchAuthRepoListByUserId" {
		t.Errorf("path = %q", gotPath)
	}
	if gotQuery != "pageNum=1&pageSize=20&projectId=105799&searchRepoName=iotc&userId=98765" {
		t.Errorf("query = %q", gotQuery)
	}
	if len(page.Items) != 1 || page.Items[0].ID != 477819 || page.Total != 1 {
		t.Errorf("page = %+v", page)
	}
	if _, err := c.ListUserRepositories(context.Background(), "105799", "", 1, 20, ""); err == nil {
		t.Error("empty user id should fail")
	}
	if _, err := c.ListUserRepositories(context.Background(), "", "98765", 1, 20, ""); err == nil {
		t.Error("empty project id should fail")
	}
}

func TestMRDiffStatsPagesThroughFileChanges(t *testing.T) {
	var detailCalls, fileCalls int32
	var lastBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/codebackend/codeoutward/srdcode/v2/repoDetail":
			atomic.AddInt32(&detailCalls, 1)
			if got := r.URL.Query().Get("repoFullName"); got != "zzzhhw/iotc" {
				t.Errorf("repoDetail repoFullName = %q", got)
			}
			_, _ = io.WriteString(w, `{"code":"200","data":{"id":477819,"repoFullName":"zzzhhw/iotc","gerritClusterUrl":"https://code.srdcloud.cn/"}}`)
		case "/api/codebackend/codeoutward/srdcode/v2/mergeRequest/fileChanges":
			n := atomic.AddInt32(&fileCalls, 1)
			raw, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(raw, &lastBody)
			if n == 1 {
				_, _ = io.WriteString(w, `{"code":"200","data":{"dataCount":3,"dataList":[
					{"fileName":"a.go","diffType":"E","addLines":10,"delLines":2},
					{"fileName":"b.go","diffType":"A","addLines":5,"delLines":0}
				]}}`)
				return
			}
			_, _ = io.WriteString(w, `{"code":"200","data":{"dataCount":3,"dataList":[
				{"fileName":"c.go","diffType":"D","addLines":0,"delLines":7}
			]}}`)
		default:
			t.Errorf("unexpected path %q", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	c := NewClient(Config{BaseURL: srv.URL, Account: "acct", Secret: "sec"})
	stats, err := c.MRDiffStats(context.Background(), "zzzhhw/iotc", "1895")
	if err != nil {
		t.Fatalf("MRDiffStats: %v", err)
	}
	if stats.Additions != 15 || stats.Deletions != 9 || stats.ChangedFiles != 3 {
		t.Errorf("stats = %+v, want 15/9/3", stats)
	}
	if detailCalls != 1 || fileCalls != 2 {
		t.Errorf("calls = detail:%d file:%d, want 1/2", detailCalls, fileCalls)
	}
	if got := lastBody["mergeId"]; got != "1895" {
		t.Errorf("mergeId = %v, want string 1895", got)
	}
	if got := lastBody["repoId"]; got != float64(477819) {
		t.Errorf("repoId = %v, want 477819", got)
	}
	pageCfg, _ := lastBody["pageConfig"].(map[string]any)
	if pageCfg["pageNum"] != float64(2) || pageCfg["pageSize"] != float64(mrFileChangesPageSize) {
		t.Errorf("pageConfig = %v", pageCfg)
	}
}

func TestAPIErrorOnBusinessCode(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"code":"500","message":"boom","msg":"also boom"}`)
	}))
	defer srv.Close()

	c := NewClient(Config{BaseURL: srv.URL, Account: "acct", Secret: "sec"})
	_, err := c.ListProjects(context.Background(), 1, 10)
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		t.Fatalf("err = %v, want *APIError", err)
	}
	if apiErr.Code != "500" || apiErr.Message != "boom" {
		t.Errorf("apiErr = %+v", apiErr)
	}
}

func TestCallAPIHandlesTimestampSkewAndSurfacesGatewayMessage(t *testing.T) {
	var calls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if calls == 1 {
			w.WriteHeader(http.StatusForbidden)
			_, _ = io.WriteString(w, `{"Status":403,"Detail":"{\"optResult\":4100,\"msg\":\"非法时间戳错误\",\"type\":\"\"}"}`)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"code":"0","message":"","data":[]}`)
	}))
	defer srv.Close()

	c := NewClient(Config{BaseURL: srv.URL, Account: "acct", Secret: "sec"})
	if _, err := c.ListProjects(context.Background(), 1, 10); err != nil {
		t.Fatalf("ListProjects should recover from timestamp skew: %v", err)
	}
	if calls != 2 {
		t.Fatalf("calls = %d, want 2", calls)
	}
	if c.clockOffset.Load() != -10 {
		t.Errorf("clockOffset = %d, want -10", c.clockOffset.Load())
	}

	srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusExpectationFailed)
		_, _ = io.WriteString(w, `{"Status":417,"Detail":"{\"msg\":\"请求太频繁\",\"type\":\"apiLimit\"}"}`)
	}))
	defer srv2.Close()
	c2 := NewClient(Config{BaseURL: srv2.URL, Account: "acct", Secret: "sec"})
	_, err := c2.ListProjects(context.Background(), 1, 10)
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		t.Fatalf("err = %v, want *APIError", err)
	}
	if apiErr.Status != http.StatusExpectationFailed || apiErr.Message != "请求太频繁 (apiLimit)" {
		t.Errorf("apiErr = %+v", apiErr)
	}
}

func TestCodeAPIsDisabledWithoutCredentials(t *testing.T) {
	c := NewClient(Config{BaseURL: "https://example.invalid"})
	if _, err := c.ListProjects(context.Background(), 1, 10); !errors.Is(err, ErrDisabled) {
		t.Fatalf("ListProjects err = %v, want ErrDisabled", err)
	}
	if _, err := c.MRDiffStats(context.Background(), "a/b", "1"); !errors.Is(err, ErrDisabled) {
		t.Fatalf("MRDiffStats err = %v, want ErrDisabled", err)
	}
}
