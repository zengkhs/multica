package srdcloud

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestListBranchesAndResolve(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/codebackend/codeoutward/srdcode/v2/searchAuthBranchList" {
			t.Errorf("path = %q", r.URL.Path)
		}
		if r.URL.Query().Get("repoId") != "477819" {
			t.Errorf("query = %q", r.URL.RawQuery)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"code":"200","data":{"dataList":[
			{"branchId":35592,"name":"agent/issue-1","head":false},
			{"branchId":35591,"name":"master","head":true}
		],"pageCount":1}}`)
	}))
	defer srv.Close()

	c := NewClient(Config{BaseURL: srv.URL, Account: "acct", Secret: "sec"})
	branches, pages, err := c.ListBranches(context.Background(), 477819, "agent/issue-1", 1, 100)
	if err != nil {
		t.Fatalf("ListBranches: %v", err)
	}
	if pages != 1 || len(branches) != 2 || branches[0].BranchID != 35592 {
		t.Fatalf("branches = %+v pages=%d", branches, pages)
	}
	id, err := c.ResolveBranchID(context.Background(), 477819, "agent/issue-1")
	if err != nil || id != 35592 {
		t.Fatalf("ResolveBranchID = %d, %v", id, err)
	}
	if _, err := c.ResolveBranchID(context.Background(), 477819, "missing"); err == nil {
		t.Error("missing branch should error")
	}
}

func TestCreateMergeRequestPayload(t *testing.T) {
	var gotPath string
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		if r.Header.Get("account") != "acct" || r.Header.Get("time-stamp") == "" || r.Header.Get("authorization") == "" {
			t.Errorf("missing signature headers: %v", r.Header)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"code":"200","data":{"mergeId":9001}}`)
	}))
	defer srv.Close()

	c := NewClient(Config{BaseURL: srv.URL, Account: "acct", Secret: "sec"})
	id, err := c.CreateMergeRequest(context.Background(), CreateMergeRequestInput{
		RepoID: 477819, TargetBranchID: 35591, SourceBranchID: 35592,
		Title: "MUL-123: fix", Description: "body", UserID: 12345,
	})
	if err != nil {
		t.Fatalf("CreateMergeRequest: %v", err)
	}
	if id != 9001 {
		t.Errorf("id = %d", id)
	}
	if gotPath != "/api/codebackend/codeoutward/srdcode/v2/addCodeMerge" {
		t.Errorf("path = %q", gotPath)
	}
	for key, want := range map[string]any{
		"repoId": float64(477819), "targetBranchId": float64(35591),
		"resourceBranchId": float64(35592), "resourceType": float64(0),
		"userId": float64(12345), "title": "MUL-123: fix",
	} {
		if gotBody[key] != want {
			t.Errorf("body[%s] = %v, want %v", key, gotBody[key], want)
		}
	}
}

func TestCreateMergeRequestRejectsIncomplete(t *testing.T) {
	c := NewClient(Config{BaseURL: "https://example.com", Account: "a", Secret: "s"})
	if _, err := c.CreateMergeRequest(context.Background(), CreateMergeRequestInput{Title: "x"}); err == nil {
		t.Error("incomplete input should error")
	}
}

func TestAddCommentsPayload(t *testing.T) {
	var globalBody, inlineBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := map[string]any{}
		_ = json.NewDecoder(r.Body).Decode(&body)
		switch r.URL.Path {
		case "/api/codebackend/codeoutward/srdcode/v2/addGlobalComment":
			globalBody = body
			_, _ = io.WriteString(w, `{"code":"200","data":{"commentId":11}}`)
		case "/api/codebackend/codeoutward/srdcode/v2/addComment":
			inlineBody = body
			_, _ = io.WriteString(w, `{"code":"200","data":{"commentId":12}}`)
		default:
			t.Errorf("unexpected path %q", r.URL.Path)
		}
	}))
	defer srv.Close()

	c := NewClient(Config{BaseURL: srv.URL, Account: "acct", Secret: "sec"})
	gid, err := c.AddGlobalComment(context.Background(), AddGlobalCommentInput{
		MergeID: 9001, RepoFullName: "a/b", BranchName: "feature",
		Comment: "looks good", UserID: 42, Robot: true, RobotName: "Multica Agent",
	})
	if err != nil || gid != 11 {
		t.Fatalf("AddGlobalComment = %d, %v", gid, err)
	}
	if globalBody["robotComment"] != float64(1) || globalBody["robotName"] != "Multica Agent" || globalBody["userId"] != float64(42) {
		t.Errorf("global body = %+v", globalBody)
	}
	iid, err := c.AddInlineComment(context.Background(), AddInlineCommentInput{
		MergeID: 9001, RepoFullName: "a/b", BranchName: "feature", CommitID: "abc123",
		FilePath: "main.go", StartLine: 10, EndLine: 12, Comment: "nit", UserID: 42,
	})
	if err != nil || iid != 12 {
		t.Fatalf("AddInlineComment = %d, %v", iid, err)
	}
	if inlineBody["commitId"] != "abc123" || inlineBody["filePath"] != "main.go" || inlineBody["robotComment"] != float64(0) {
		t.Errorf("inline body = %+v", inlineBody)
	}
}

func TestAddCommentsRejectIncomplete(t *testing.T) {
	c := NewClient(Config{BaseURL: "https://example.com", Account: "a", Secret: "s"})
	if _, err := c.AddGlobalComment(context.Background(), AddGlobalCommentInput{}); err == nil {
		t.Error("incomplete global comment should error")
	}
	if _, err := c.AddInlineComment(context.Background(), AddInlineCommentInput{}); err == nil {
		t.Error("incomplete inline comment should error")
	}
}
