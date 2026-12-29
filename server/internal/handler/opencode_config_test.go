package handler

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/multica-ai/multica/server/pkg/protocol"
)

func TestCliConfigOptionsRequireRuntimeCapability(t *testing.T) {
	none := cliConfigOptionsFor(nil)
	if len(none) != 1 || none[0].ID != cliConfigCodefreeO || !none[0].Builtin {
		t.Fatalf("without capability = %+v", none)
	}
	with := cliConfigOptionsFor(map[string]bool{
		protocol.DaemonCapabilityConfigurableCLIOpencodeV1: true,
	})
	if len(with) != 2 || with[0].ID != cliConfigOpencode || !with[0].Configurable {
		t.Fatalf("with capability = %+v", with)
	}
}

func TestNormalizeOpencodeSelection(t *testing.T) {
	in := opencodeConfigSelection{
		Models: []string{" Qwen3.8-27B-TokenPlan ", "", "Qwen3.8-27B-TokenPlan"},
		Mcps:   []string{"mcp-api", " mcp-api ", "mcp-drawio"},
	}
	got := normalizeOpencodeSelection(in)
	if len(got.Models) != 1 || got.Models[0] != "Qwen3.8-27B-TokenPlan" {
		t.Fatalf("models = %#v", got.Models)
	}
	if len(got.Mcps) != 2 || got.Mcps[0] != "mcp-api" || got.Mcps[1] != "mcp-drawio" {
		t.Fatalf("mcps = %#v", got.Mcps)
	}
}

func TestValidateOpencodeSelection(t *testing.T) {
	cat := &gatewayCatalog{Models: []string{"Qwen3.8-27B-TokenPlan", "GLM-5.3-TokenPlan"}}
	cat.Servers = append(cat.Servers, struct {
		Slug string `json:"slug"`
		Name string `json:"name"`
	}{Slug: "mcp-api", Name: "API 中心"})

	if err := validateOpencodeSelection(opencodeConfigSelection{
		Models: []string{"GLM-5.3-TokenPlan"}, Mcps: []string{"mcp-api"},
	}, cat); err != nil {
		t.Fatalf("expected valid selection: %v", err)
	}
	cases := []struct {
		name string
		sel  opencodeConfigSelection
	}{
		{"unknown model", opencodeConfigSelection{Models: []string{"gpt-9"}}},
		{"unknown mcp", opencodeConfigSelection{Mcps: []string{"mcp-nope"}}},
		{"bad slug", opencodeConfigSelection{Mcps: []string{"Bad_Slug!"}}},
		{"too many models", opencodeConfigSelection{Models: make([]string, opencodeConfigMaxModels+1)}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := validateOpencodeSelection(tc.sel, cat); err == nil {
				t.Fatal("expected validation error")
			}
		})
	}
}

func TestNormalizeAndValidateCustomProviders(t *testing.T) {
	providers := normalizeCustomProviders([]cliCustomProvider{{
		Name:    " my-deepseek ",
		Label:   " My DeepSeek ",
		BaseURL: " https://api.deepseek.com/v1 ",
		APIKey:  " sk-secret-12345678 ",
		Models: []cliCustomProviderModel{
			{ID: " deepseek-chat ", Name: " DeepSeek Chat "},
			{ID: "deepseek-chat", Name: "dup"},
			{ID: "  ", Name: "blank"},
		},
	}})
	if len(providers) != 1 || providers[0].Name != "my-deepseek" || providers[0].BaseURL != "https://api.deepseek.com/v1" {
		t.Fatalf("normalized = %+v", providers)
	}
	if len(providers[0].Models) != 1 || providers[0].Models[0].ID != "deepseek-chat" || providers[0].Models[0].Name != "DeepSeek Chat" {
		t.Fatalf("models = %+v", providers[0].Models)
	}
	if err := validateCustomProviders(providers); err != nil {
		t.Fatalf("expected valid providers: %v", err)
	}

	valid := cliCustomProvider{
		Name: "my-deepseek", BaseURL: "https://api.deepseek.com/v1",
		Models: []cliCustomProviderModel{{ID: "deepseek-chat"}},
	}
	cases := []struct {
		name string
		in   cliCustomProvider
	}{
		{"bad name", cliCustomProvider{Name: "My_Provider", BaseURL: "https://x.test/v1", Models: valid.Models}},
		{"reserved name", cliCustomProvider{Name: "multica-gateway", BaseURL: "https://x.test/v1", Models: valid.Models}},
		{"bad url", cliCustomProvider{Name: "p", BaseURL: "ftp://x.test", Models: valid.Models}},
		{"no models", cliCustomProvider{Name: "p", BaseURL: "https://x.test/v1"}},
		{"too many models", cliCustomProvider{Name: "p", BaseURL: "https://x.test/v1",
			Models: make([]cliCustomProviderModel, cliConfigMaxProviderModels+1)}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := validateCustomProviders([]cliCustomProvider{tc.in}); err == nil {
				t.Fatal("expected validation error")
			}
		})
	}
	if err := validateCustomProviders([]cliCustomProvider{valid, valid}); err == nil {
		t.Fatal("expected duplicate provider error")
	}
}

func TestMergeCustomProviderKeysAndMask(t *testing.T) {
	existing := []cliCustomProvider{{
		Name: "my-deepseek", BaseURL: "https://api.deepseek.com/v1", APIKey: "sk-old-secret-key",
		Models: []cliCustomProviderModel{{ID: "deepseek-chat"}},
	}}
	merged := mergeCustomProviderKeys([]cliCustomProvider{
		{Name: "my-deepseek", BaseURL: "https://api.deepseek.com/v1"},
		{Name: "new-provider", BaseURL: "https://x.test/v1", APIKey: "sk-new"},
	}, existing)
	if merged[0].APIKey != "sk-old-secret-key" {
		t.Fatalf("existing key not preserved: %+v", merged[0])
	}
	if merged[1].APIKey != "sk-new" {
		t.Fatalf("new key lost: %+v", merged[1])
	}
	views := customProviderViews(merged)
	if views[0].HasAPIKey != true || views[0].APIKeyMask != "sk-...-key" || strings.Contains(views[0].APIKeyMask, "old-secret") {
		t.Fatalf("mask = %+v", views[0])
	}
}

func TestFetchGatewayCatalog(t *testing.T) {
	var gotPath, gotToken string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.RequestURI()
		gotToken = r.Header.Get("X-Admin-Token")
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"models":["Qwen3.8-27B-TokenPlan"],"servers":[{"slug":"mcp-api","name":"API"}],"catalog_error":""}`)
	}))
	defer srv.Close()
	h := newTestHandler(Config{})
	h.RuntimeHosts = &RuntimeHostProvisioner{
		GatewayURL:        srv.URL,
		GatewayAdminToken: "admin-secret",
		HTTPClient:        srv.Client(),
	}
	cat, err := h.fetchGatewayCatalog(context.Background(), "365202")
	if err != nil {
		t.Fatalf("fetchGatewayCatalog: %v", err)
	}
	if gotPath != "/admin/mcp-catalog?user_id=365202" || gotToken != "admin-secret" {
		t.Fatalf("request path=%q token=%q", gotPath, gotToken)
	}
	if len(cat.Models) != 1 || len(cat.Servers) != 1 || cat.Servers[0].Slug != "mcp-api" {
		t.Fatalf("catalog = %+v", cat)
	}
}

func TestOpencodeConfigDisabledWithoutGateway(t *testing.T) {
	h := newTestHandler(Config{})
	rec := httptest.NewRecorder()
	h.GetMyOpencodeConfig(rec, httptest.NewRequest(http.MethodGet, "/api/rdcloud/opencode-config", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), `"enabled":false`) {
		t.Fatalf("body = %s", rec.Body.String())
	}
}

func requireOpencodeConfigSchema(t *testing.T) {
	t.Helper()
	if testHandler == nil || testPool == nil {
		t.Skip("database not available")
	}
	var exists bool
	if err := testPool.QueryRow(context.Background(), `
		SELECT EXISTS (
			SELECT 1 FROM information_schema.columns
			WHERE table_name = 'runtime_host_cli_config' AND column_name = 'custom_providers'
		)`).Scan(&exists); err != nil {
		t.Fatalf("probe runtime_host_cli_config: %v", err)
	}
	if !exists {
		t.Skip("migration 986 not applied")
	}
}

func TestOpencodeConfigSaveAndRevokeWithDB(t *testing.T) {
	requireOpencodeConfigSchema(t)
	h := testHandler
	userID := uuid.NewString()
	if _, err := testPool.Exec(context.Background(), `INSERT INTO "user" (id, email, name) VALUES ($1, $2, $3)`,
		userID, "opencode-"+userID[:8]+"@example.test", "Opencode Test"); err != nil {
		t.Fatalf("insert user: %v", err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"models":["Qwen3.8-27B-TokenPlan"],"servers":[{"slug":"mcp-api","name":"API"}]}`)
	}))
	defer srv.Close()
	old := h.RuntimeHosts
	defer func() { h.RuntimeHosts = old }()
	h.RuntimeHosts = &RuntimeHostProvisioner{GatewayURL: srv.URL, HTTPClient: srv.Client()}

	req := httptest.NewRequest(http.MethodPut, "/api/rdcloud/opencode-config",
		strings.NewReader(`{"cli":"opencode","models":["Qwen3.8-27B-TokenPlan"],"mcps":["mcp-api"],"custom_providers":[{"name":"my-deepseek","label":"My DeepSeek","base_url":"https://api.deepseek.com/v1","api_key":"sk-old-secret-key","models":[{"id":"deepseek-chat","name":"DeepSeek Chat"}]}]}`))
	req.Header.Set("X-User-ID", userID)
	rec := httptest.NewRecorder()
	h.UpdateMyOpencodeConfig(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("save status=%d body=%s", rec.Code, rec.Body.String())
	}
	var out opencodeConfigResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode save: %v", err)
	}
	if out.Version != 1 || len(out.Selection.Models) != 1 || len(out.Selection.Mcps) != 1 {
		t.Fatalf("saved response = %+v", out)
	}
	if len(out.CustomProviders) != 1 || !out.CustomProviders[0].HasAPIKey || strings.Contains(rec.Body.String(), "sk-old-secret-key") {
		t.Fatalf("custom providers must be masked: %s", rec.Body.String())
	}

	// Re-saving with an empty api_key keeps the stored key.
	req = httptest.NewRequest(http.MethodPut, "/api/rdcloud/opencode-config",
		strings.NewReader(`{"cli":"opencode","models":[],"mcps":[],"custom_providers":[{"name":"my-deepseek","label":"Renamed","base_url":"https://api.deepseek.com/v1","api_key":"","models":[{"id":"deepseek-chat"}]}]}`))
	req.Header.Set("X-User-ID", userID)
	rec = httptest.NewRecorder()
	h.UpdateMyOpencodeConfig(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("second save status=%d body=%s", rec.Code, rec.Body.String())
	}
	var stored []byte
	if err := testPool.QueryRow(context.Background(), `
		SELECT custom_providers FROM runtime_host_cli_config WHERE user_id = $1 AND cli = 'opencode'`, userID).
		Scan(&stored); err != nil {
		t.Fatalf("read stored providers: %v", err)
	}
	if !strings.Contains(string(stored), "sk-old-secret-key") {
		t.Fatalf("stored providers lost api_key: %s", stored)
	}

	revokeReq := httptest.NewRequest(http.MethodDelete, "/api/rdcloud/opencode-config", nil)
	revokeReq.Header.Set("X-User-ID", userID)
	rec = httptest.NewRecorder()
	h.RevokeMyOpencodeConfig(rec, revokeReq)
	if rec.Code != http.StatusOK {
		t.Fatalf("revoke status=%d body=%s", rec.Code, rec.Body.String())
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode revoke: %v", err)
	}
	if out.Version != 3 || len(out.Selection.Models) != 0 || len(out.Selection.Mcps) != 0 || len(out.CustomProviders) != 0 {
		t.Fatalf("revoked response = %+v", out)
	}
}

func TestParseCustomProviderModelIDs(t *testing.T) {
	raw := []json.RawMessage{
		json.RawMessage(`{"id":"gpt-4o","display_name":"GPT-4o"}`),
		json.RawMessage(`{"id":"gpt-4o","name":"duplicate"}`),
		json.RawMessage(`"deepseek-chat"`),
		json.RawMessage(`{"id":""}`),
	}
	got := parseCustomProviderModelIDs(raw)
	if len(got) != 2 || got[0].ID != "gpt-4o" || got[0].Name != "GPT-4o" || got[1].ID != "deepseek-chat" {
		t.Fatalf("models = %+v", got)
	}
}

func TestBlockedProviderHost(t *testing.T) {
	for _, host := range []string{"localhost", "127.0.0.1", "169.254.169.254", "[::1]", "0.0.0.0"} {
		if !blockedProviderHost(host) {
			t.Fatalf("expected blocked: %s", host)
		}
	}
	for _, host := range []string{"api.openai.com", "10.10.40.102", "192.168.28.177"} {
		if blockedProviderHost(host) {
			t.Fatalf("unexpectedly blocked: %s", host)
		}
	}
}
