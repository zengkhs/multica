package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/multica-ai/multica/server/pkg/protocol"
)

func TestOpencodeConfigApplyWritesSelectionAndInvokesHelper(t *testing.T) {
	home := t.TempDir()
	helper := filepath.Join(t.TempDir(), "opencode-config.mjs")
	if err := os.WriteFile(helper, []byte("// stub\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	var gotName string
	var gotArgs []string
	var gotSelection map[string]any
	run := func(_ context.Context, name string, args ...string) ([]byte, error) {
		gotName = name
		gotArgs = args
		raw, err := os.ReadFile(filepath.Join(home, ".multica", "opencode-selection.json"))
		if err != nil {
			return nil, err
		}
		if err := json.Unmarshal(raw, &gotSelection); err != nil {
			return nil, err
		}
		return []byte("[opencode-config] applied\n"), nil
	}
	err := cliConfigApply(context.Background(), home, helper, filepath.Join(".multica", "opencode-selection.json"), protocol.DaemonHeartbeatPendingCliConfig{Cli: "opencode",
		Version: 7,
		Models:  []string{"Qwen3.8-27B-TokenPlan"},
		Mcps:    []string{"mcp-api"},
	}, run)
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	if gotName != "node" || len(gotArgs) != 2 || gotArgs[0] != helper || gotArgs[1] != "apply" {
		t.Fatalf("invocation: %s %v", gotName, gotArgs)
	}
	if gotSelection["version"] != float64(7) {
		t.Fatalf("selection = %+v", gotSelection)
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(filepath.Join(home, ".multica", "opencode-selection.json"))
		if err != nil || info.Mode().Perm() != 0o600 {
			t.Fatalf("selection mode: %v %v", info, err)
		}
	}
}

func TestOpencodeConfigRevokeOnEmptySelection(t *testing.T) {
	home := t.TempDir()
	helper := filepath.Join(t.TempDir(), "opencode-config.mjs")
	if err := os.WriteFile(helper, []byte("// stub\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	var gotMode string
	run := func(_ context.Context, _ string, args ...string) ([]byte, error) {
		gotMode = args[len(args)-1]
		return nil, nil
	}
	if err := cliConfigApply(context.Background(), home, helper, filepath.Join(".multica", "opencode-selection.json"),
		protocol.DaemonHeartbeatPendingCliConfig{Cli: "opencode", Version: 3}, run); err != nil {
		t.Fatalf("revoke: %v", err)
	}
	if gotMode != "revoke" {
		t.Fatalf("mode = %q", gotMode)
	}
}

func TestOpencodeConfigApplyWithCustomProvidersOnly(t *testing.T) {
	home := t.TempDir()
	helper := filepath.Join(t.TempDir(), "opencode-config.mjs")
	if err := os.WriteFile(helper, []byte("// stub\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	var gotMode string
	var gotSelection map[string]any
	run := func(_ context.Context, _ string, args ...string) ([]byte, error) {
		gotMode = args[len(args)-1]
		raw, err := os.ReadFile(filepath.Join(home, ".multica", "opencode-selection.json"))
		if err != nil {
			return nil, err
		}
		return nil, json.Unmarshal(raw, &gotSelection)
	}
	err := cliConfigApply(context.Background(), home, helper, filepath.Join(".multica", "opencode-selection.json"),
		protocol.DaemonHeartbeatPendingCliConfig{
			Cli: "opencode", Version: 2,
			CustomProviders: []protocol.DaemonCliCustomProvider{{
				Name: "my-deepseek", Label: "My DeepSeek", BaseURL: "https://api.deepseek.com/v1",
				APIKey: "sk-secret", Models: []protocol.DaemonCliCustomModel{{ID: "deepseek-chat"}},
			}},
		}, run)
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	if gotMode != "apply" {
		t.Fatalf("mode = %q", gotMode)
	}
	raw, _ := json.Marshal(gotSelection)
	if !strings.Contains(string(raw), "my-deepseek") || !strings.Contains(string(raw), "custom_providers") {
		t.Fatalf("selection = %s", raw)
	}
}

func TestOpencodeConfigHelperFailureIsTruncated(t *testing.T) {
	home := t.TempDir()
	helper := filepath.Join(t.TempDir(), "opencode-config.mjs")
	if err := os.WriteFile(helper, []byte("// stub\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	long := strings.Repeat("x", opencodeMaxErrText+200)
	run := func(_ context.Context, _ string, _ ...string) ([]byte, error) {
		return []byte(long), errors.New("exit 1")
	}
	err := cliConfigApply(context.Background(), home, helper, filepath.Join(".multica", "opencode-selection.json"),
		protocol.DaemonHeartbeatPendingCliConfig{Cli: "opencode", Version: 1, Models: []string{"M"}}, run)
	if err == nil {
		t.Fatal("expected error")
	}
	if len(err.Error()) > opencodeMaxErrText+len("opencode-config apply failed: ") {
		t.Fatalf("error too long: %d", len(err.Error()))
	}
}

func TestOpencodeConfigMissingHelper(t *testing.T) {
	home := t.TempDir()
	err := cliConfigApply(context.Background(), home,
		filepath.Join(t.TempDir(), "missing.mjs"), filepath.Join(".multica", "opencode-selection.json"),
		protocol.DaemonHeartbeatPendingCliConfig{Cli: "opencode", Version: 1},
		func(context.Context, string, ...string) ([]byte, error) { return nil, nil })
	if err == nil || !strings.Contains(err.Error(), "CLI config helper unavailable") {
		t.Fatalf("expected missing helper error, got %v", err)
	}
}
