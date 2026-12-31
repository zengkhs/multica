package srdcloud

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func testSigningSecret() (secret string, key []byte) {
	key = []byte("test-signing-key")
	return base64.StdEncoding.EncodeToString(key), key
}

func writeSSE(w http.ResponseWriter, payload string) {
	w.Header().Set("Content-Type", "text/event-stream")
	_, _ = io.WriteString(w, "event: message\ndata: "+payload+"\n\n")
}

func TestMCPClientListRepositoriesSignsAndParses(t *testing.T) {
	secret, key := testSigningSecret()
	var (
		gotHeaders http.Header
		gotRPC     map[string]any
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotHeaders = r.Header.Clone()
		if err := json.NewDecoder(r.Body).Decode(&gotRPC); err != nil {
			t.Errorf("decode request: %v", err)
		}
		writeSSE(w, `{"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":"{\"code\":0,\"data\":{\"dataList\":[{\"repoId\":476745,\"repositoryDisplayName\":\"es-sync\",\"repositoryName\":\"es-sync\",\"repoFullName\":\"zhcszyb/es-sync\"}],\"dataCount\":44,\"pageNum\":1,\"pageCount\":1},\"msg\":\"成功\"}"}],"isError":false}}`)
	}))
	defer srv.Close()

	c := NewMCPClient(MCPConfig{URL: srv.URL, SigningSecret: secret, ClientID: "app-1", CodeHost: "https://code.example.com/"})
	if !c.Enabled() {
		t.Fatal("MCP client should be enabled")
	}
	page, err := c.ListMCPRepositories(context.Background(), "cf-token", "273533", "zhcszyb", 1, 100, "es")
	if err != nil {
		t.Fatalf("ListMCPRepositories: %v", err)
	}
	if page.Total != 44 || page.Page != 1 || page.PageCount != 1 || len(page.Items) != 1 {
		t.Fatalf("page = %+v", page)
	}
	if page.Items[0].ID != 476745 || page.Items[0].FullName != "zhcszyb/es-sync" {
		t.Errorf("item = %+v", page.Items[0])
	}
	if got := c.RepoCloneURL(page.Items[0].FullName); got != "https://code.example.com/zhcszyb/es-sync.git" {
		t.Errorf("clone url = %q", got)
	}
	if gotHeaders.Get("X-Cf-Token") != "cf-token" || gotHeaders.Get("userId") != "273533" ||
		gotHeaders.Get("projectId") != "0" || gotHeaders.Get("clientType") != "codefree-o" ||
		gotHeaders.Get("mcpId") != "21" {
		t.Errorf("auth headers = %v", gotHeaders)
	}
	ts := gotHeaders.Get("X-Cf-Timestamp")
	nonce := gotHeaders.Get("X-Cf-Nonce")
	if ts == "" || nonce == "" || gotHeaders.Get("X-Cf-AppId") != "app-1" {
		t.Errorf("signature headers = %v", gotHeaders)
	}
	msg := strings.Join([]string{"POST", "app-1", ts, nonce}, "\n")
	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write([]byte(msg))
	wantSig := base64.StdEncoding.EncodeToString(mac.Sum(nil))
	if gotHeaders.Get("X-Cf-Signature") != wantSig {
		t.Errorf("signature = %q, want %q", gotHeaders.Get("X-Cf-Signature"), wantSig)
	}
	if gotRPC["method"] != "tools/call" {
		t.Errorf("rpc method = %v", gotRPC["method"])
	}
	params := gotRPC["params"].(map[string]any)
	if params["name"] != "repository_list" {
		t.Errorf("tool = %v", params["name"])
	}
	args := params["arguments"].(map[string]any)
	if args["projName"] != "zhcszyb" || args["isParentProj"] != float64(1) ||
		args["pageNum"] != float64(1) || args["pageSize"] != float64(100) ||
		args["repositoryName"] != "es" {
		t.Errorf("args = %v", args)
	}
}

func TestMCPClientListProjectsUsesUserCenter(t *testing.T) {
	secret, _ := testSigningSecret()
	var gotMCPID string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMCPID = r.Header.Get("mcpId")
		writeSSE(w, `{"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":"{\"projects\":[{\"projectId\":\"99682\",\"projectName\":\"zhcszyb\",\"projectDisplayName\":\"智慧城市事业部项目集\",\"companyName\":\"智慧城市事业部\"}]}"}],"isError":false}}`)
	}))
	defer srv.Close()

	c := NewMCPClient(MCPConfig{URL: srv.URL, SigningSecret: secret, ClientID: "app-1"})
	projects, err := c.ListMCPProjects(context.Background(), "cf-token", "273533")
	if err != nil {
		t.Fatalf("ListMCPProjects: %v", err)
	}
	if gotMCPID != "1036" {
		t.Errorf("mcpId = %q, want 1036", gotMCPID)
	}
	if len(projects) != 1 || projects[0].ProjectID != "99682" || projects[0].ProjectName != "zhcszyb" {
		t.Fatalf("projects = %+v", projects)
	}
}

func TestMCPClientSurfacesBusinessError(t *testing.T) {
	secret, _ := testSigningSecret()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeSSE(w, `{"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":"{\"code\":2019,\"msg\":\"仓库列表查询失败\"}"}],"isError":false}}`)
	}))
	defer srv.Close()

	c := NewMCPClient(MCPConfig{URL: srv.URL, SigningSecret: secret, ClientID: "app-1"})
	_, err := c.ListMCPRepositories(context.Background(), "cf-token", "273533", "zhcszyb", 1, 20, "")
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		t.Fatalf("err = %v, want APIError", err)
	}
	if apiErr.Code != "2019" || apiErr.Message != "仓库列表查询失败" {
		t.Errorf("apiErr = %+v", apiErr)
	}
}

func TestMCPClientSurfacesGatewayError(t *testing.T) {
	secret, _ := testSigningSecret()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotAcceptable)
		_, _ = io.WriteString(w, `{"Status":406,"Detail":"认证失败,可能原因:鉴权字段未传或鉴权路由不匹配"}`)
	}))
	defer srv.Close()

	c := NewMCPClient(MCPConfig{URL: srv.URL, SigningSecret: secret, ClientID: "app-1"})
	_, err := c.ListMCPProjects(context.Background(), "cf-token", "273533")
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		t.Fatalf("err = %v, want APIError", err)
	}
	if apiErr.Status != http.StatusNotAcceptable || apiErr.Message != "认证失败,可能原因:鉴权字段未传或鉴权路由不匹配" {
		t.Errorf("apiErr = %+v", apiErr)
	}
}

func TestMCPClientDisabledWithoutSigningConfig(t *testing.T) {
	c := NewMCPClient(MCPConfig{URL: "http://127.0.0.1:1", ClientID: "app-1"})
	if c.Enabled() {
		t.Fatal("client without signing secret should be disabled")
	}
	if _, err := c.ListMCPProjects(context.Background(), "tok", "1"); !errors.Is(err, ErrDisabled) {
		t.Fatalf("err = %v, want ErrDisabled", err)
	}
	bad := NewMCPClient(MCPConfig{URL: "http://127.0.0.1:1", ClientID: "app-1", SigningSecret: "not-base64!"})
	if bad.Enabled() {
		t.Fatal("client with invalid signing secret should be disabled")
	}
}

func TestParseMCPToolResponsePlainJSON(t *testing.T) {
	raw := []byte(`{"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":"{\"code\":0,\"data\":{}}"}],"isError":false}}`)
	msg, err := parseMCPToolResponse("application/json", raw, 1)
	if err != nil {
		t.Fatalf("parseMCPToolResponse: %v", err)
	}
	if msg.Result == nil || len(msg.Result.Content) != 1 {
		t.Fatalf("msg = %+v", msg)
	}
}
