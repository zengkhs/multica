package daemon

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

// codefree-o keeps its user config under ~/.codefree-o/.config; the
// root-level file is a legacy fallback and must lose to the documented one.
func TestCodefreeoUserConfigPathPrecedence(t *testing.T) {
	home := t.TempDir()
	rootDir := filepath.Join(home, ".codefree-o")
	configDir := filepath.Join(rootDir, ".config")
	if err := os.MkdirAll(configDir, 0o755); err != nil {
		t.Fatal(err)
	}
	rootPath := filepath.Join(rootDir, "codefree.json")
	configPath := filepath.Join(configDir, "codefree.json")
	if err := os.WriteFile(rootPath, []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := codefreeoUserConfigPath(home); got != rootPath {
		t.Fatalf("legacy-only path = %q, want %q", got, rootPath)
	}
	if err := os.WriteFile(configPath, []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := codefreeoUserConfigPath(home); got != configPath {
		t.Fatalf("documented path = %q, want %q", got, configPath)
	}
}

func TestLoadConfiguredModelsFromCodefreeoConfig(t *testing.T) {
	home := t.TempDir()
	configDir := filepath.Join(home, ".codefree-o", ".config")
	if err := os.MkdirAll(configDir, 0o755); err != nil {
		t.Fatal(err)
	}
	config := `{
  // codefree-o uses the same OpenCode-compatible provider schema.
  "provider": {
    "srdcloud": {
      "models": {
        "telechat-52b": { "name": "TeleChat 52B" }
      }
    }
  }
}`
	if err := os.WriteFile(filepath.Join(configDir, "codefree.json"), []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	models, err := loadConfiguredModelsFromUserConfig(codefreeoUserConfigPath(home))
	if err != nil {
		t.Fatal(err)
	}
	if len(models) != 1 || models[0].ID != "srdcloud/telechat-52b" || models[0].Label != "TeleChat 52B" {
		t.Fatalf("models = %+v", models)
	}
}

func TestCodefreeoMcpConfigLoadsJSONCAndAgentWins(t *testing.T) {
	home := t.TempDir()
	redirectTestHome(t, home)
	t.Setenv("USERPROFILE", home)
	configDir := filepath.Join(home, ".codefree-o", ".config")
	if err := os.MkdirAll(configDir, 0o755); err != nil {
		t.Fatal(err)
	}
	config := `{
  // codefree-o uses the OpenCode-compatible top-level mcp key.
  "mcp": {
    "runtime-only": {"command": "runtime-cmd"},
    "shared": {"url": "https://runtime.example/mcp"},
  },
}`
	if err := os.WriteFile(filepath.Join(configDir, "codefree.jsonc"), []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}

	merged, err := mergeRuntimeAndAgentMcpConfig("codefreeo", "", json.RawMessage(`{"mcp":{"shared":{"command":"agent-shared"},"agent-only":{"command":"agent-cmd"}}}`), nil)
	if err != nil {
		t.Fatal(err)
	}
	var document struct {
		McpServers map[string]map[string]any `json:"mcpServers"`
	}
	if err := json.Unmarshal(merged, &document); err != nil {
		t.Fatal(err)
	}
	if len(document.McpServers) != 3 {
		t.Fatalf("merged servers = %#v", document.McpServers)
	}
	if got := document.McpServers["shared"]["command"]; got != "agent-shared" {
		t.Fatalf("shared command = %#v, want agent-shared", got)
	}

	servers, supported, err := listRuntimeLocalMcpServers("codefreeo", "")
	if err != nil {
		t.Fatal(err)
	}
	if !supported || len(servers) != 2 {
		t.Fatalf("supported=%v servers=%#v", supported, servers)
	}
}