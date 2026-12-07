package agent

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// codefreeo is a built-in runtime identity on the codearts protocol family,
// not a family itself: New() must reject it and ResolveBackend() must route
// it through NewRuntime with the descriptor's overrides applied.
func TestCodefreeoIsBuiltinRuntimeNotFamily(t *testing.T) {
	if IsSupportedType("codefreeo") {
		t.Fatal("codefreeo must not be a protocol family")
	}
	if !IsBuiltinRuntime("codefreeo") {
		t.Fatal("codefreeo must be a registered built-in runtime")
	}
	if _, err := New("codefreeo", Config{Logger: slog.Default()}); err == nil {
		t.Fatal("New(codefreeo) must fail; runtime identities go through NewRuntime")
	}
}

func TestCodefreeoResolveBackendAppliesOverrides(t *testing.T) {
	backend, err := ResolveBackend("codefreeo", Config{Logger: slog.Default()})
	if err != nil {
		t.Fatal(err)
	}
	cb, ok := backend.(*codeartsBackend)
	if !ok {
		t.Fatalf("backend type = %T, want *codeartsBackend", backend)
	}
	if cb.defaultExecutable != "codefree-o" {
		t.Errorf("defaultExecutable = %q, want codefree-o", cb.defaultExecutable)
	}
	if cb.providerLabel != "codefree-o" {
		t.Errorf("providerLabel = %q, want codefree-o", cb.providerLabel)
	}
	if cb.buildEnv == nil {
		t.Error("buildEnv override must be applied (codefree-o launcher exports nothing)")
	}
	if cb.resolveNative == nil {
		t.Error("resolveNative override must be applied (npm shim layout differs from CodeArts)")
	}
	if cb.cfg.provider != "codefreeo" {
		t.Errorf("cfg.provider = %q, want codefreeo", cb.cfg.provider)
	}
}

// The CodeArts family itself must keep its zero-value override fields so its
// behaviour is byte-for-byte unchanged by the codefreeo addition.
func TestCodeartsFamilyDefaultsUnchanged(t *testing.T) {
	backend, err := ResolveBackend("codearts", Config{Logger: slog.Default()})
	if err != nil {
		t.Fatal(err)
	}
	cb := backend.(*codeartsBackend)
	if cb.defaultExecutable != "" || cb.providerLabel != "" || cb.buildEnv != nil || cb.resolveNative != nil {
		t.Fatalf("family backend carries runtime overrides: %+v", cb)
	}
	if cb.executableName() != "codearts" || cb.label() != "codearts" {
		t.Fatalf("family defaults = %q/%q", cb.executableName(), cb.label())
	}
}

func TestCodefreeoDescriptorFields(t *testing.T) {
	desc, ok := BuiltinRuntimeByID("codefreeo")
	if !ok {
		t.Fatal("descriptor missing")
	}
	if desc.ProtocolFamily != "codearts" {
		t.Errorf("ProtocolFamily = %q", desc.ProtocolFamily)
	}
	if desc.DefaultCommand != "codefree-o" || desc.DefaultExecutable != "codefree-o" {
		t.Errorf("command/executable = %q/%q", desc.DefaultCommand, desc.DefaultExecutable)
	}
	if desc.EnvPrefix != "MULTICA_CODEFREEO" {
		t.Errorf("EnvPrefix = %q", desc.EnvPrefix)
	}
	if desc.DisplayName != "CodeFree-O" {
		t.Errorf("DisplayName = %q", desc.DisplayName)
	}
	if desc.SkillsDir != ".codefree-o/skills" {
		t.Errorf("SkillsDir = %q", desc.SkillsDir)
	}
	if desc.UserSkillsDir != ".codefree-o/.config/skills" {
		t.Errorf("UserSkillsDir = %q", desc.UserSkillsDir)
	}
	if desc.ModelDiscovery == nil {
		t.Error("ModelDiscovery must be set; the family command would run under the wrong identity")
	}
	if family, ok := RuntimeProtocolFamily("codefreeo"); !ok || family != "codearts" {
		t.Errorf("RuntimeProtocolFamily = %q/%v", family, ok)
	}
}

// Execute's not-found error must name codefree-o, not codearts.
func TestCodefreeoExecuteErrorUsesRuntimeLabel(t *testing.T) {
	backend, err := ResolveBackend("codefreeo", Config{
		ExecutablePath: filepath.Join(t.TempDir(), "missing-codefree-o"),
		Logger:         slog.Default(),
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = backend.Execute(context.Background(), "hi", ExecOptions{})
	if err == nil {
		t.Fatal("expected not-found error")
	}
	if !strings.Contains(err.Error(), "codefree-o") {
		t.Errorf("error %q must name codefree-o", err)
	}
	if strings.Contains(err.Error(), "codearts") {
		t.Errorf("error %q must not name codearts", err)
	}
}

// With an empty ExecutablePath the backend must fall back to the codefree-o
// binary name, never the family's codearts.
func TestCodefreeoExecuteDefaultsToCodefreeoBinary(t *testing.T) {
	backend, err := ResolveBackend("codefreeo", Config{Logger: slog.Default()})
	if err != nil {
		t.Fatal(err)
	}
	cb := backend.(*codeartsBackend)
	if cb.executableName() != "codefree-o" {
		t.Fatalf("executableName = %q", cb.executableName())
	}
}

func TestBuildCodefreeoEnvDoesNotInheritCodeartsLauncher(t *testing.T) {
	env := buildCodefreeoEnv(map[string]string{"MULTICA_CODEFREEO_TEST_MARKER": "1"})
	joined := strings.Join(env, "\n")
	if !strings.Contains(joined, "MULTICA_CODEFREEO_TEST_MARKER=1") {
		t.Error("agent custom_env must win into the child environment")
	}
	// The official codefree-o npm shim exports nothing; inheriting the
	// CodeArts launcher defaults would point the CLI at ~/.codeartsdoer.
	for _, forbidden := range []string{"SCENARIO=codeartsdoer", "KERNEL_CONFIG_DIR=", "OPENCODE_CONFIG_FILE=codearts_cli.json"} {
		if strings.Contains(joined, forbidden) {
			t.Errorf("codefree-o env must not carry CodeArts launcher default %q", forbidden)
		}
	}
}

func TestResolveCodefreeoNativeFromShim(t *testing.T) {
	dir := t.TempDir()
	shim := filepath.Join(dir, "codefree-o.cmd")
	target := filepath.Join(dir, "node_modules", "@srdcloud", "codefree-o", "bin", "codefree-o.exe")
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(target, []byte("MZ"), 0o755); err != nil {
		t.Fatal(err)
	}
	shimBody := "@ECHO off\r\nGOTO start\r\n:find_dp0\r\nSET dp0=%~dp0\r\nEXIT /b\r\n:start\r\nSETLOCAL\r\nCALL :find_dp0\r\n\"%dp0%\\node_modules\\@srdcloud\\codefree-o\\bin\\codefree-o.exe\"   %*\r\n"
	if err := os.WriteFile(shim, []byte(shimBody), 0o755); err != nil {
		t.Fatal(err)
	}

	if got := resolveCodefreeoNativeFromShim(shim, os.Stat); got != target {
		t.Fatalf("resolved = %q, want %q", got, target)
	}
	// A missing target must not resolve.
	if got := resolveCodefreeoNativeFromShim(shim, func(string) (os.FileInfo, error) { return nil, os.ErrNotExist }); got != "" {
		t.Fatalf("missing target resolved to %q", got)
	}
	// Foreign shim names must not resolve.
	if got := resolveCodefreeoNativeFromShim(filepath.Join(dir, "codearts.cmd"), os.Stat); got != "" {
		t.Fatalf("codearts.cmd resolved to %q", got)
	}
	// A shim without a %dp0% exe target must not resolve.
	broken := filepath.Join(dir, "broken.cmd")
	if err := os.WriteFile(broken, []byte("@ECHO off\r\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if got := resolveCodefreeoNativeFromShim(broken, os.Stat); got != "" {
		t.Fatalf("broken shim resolved to %q", got)
	}
}

func TestCodefreeoResumeRejectionUndetectableInheritsFamily(t *testing.T) {
	if !ResumeRejectionUndetectable("codefreeo") {
		t.Error("codefreeo speaks the codearts stream and cannot detect a refused resume")
	}
	if ResumeRejectionUndetectable("omp") || ResumeRejectionUndetectable("pi") {
		t.Error("pi-family identities must stay capable")
	}
}

func TestCodefreeoCustomArgsInheritFamilyBlocks(t *testing.T) {
	if err := ValidateCustomArgs("codefreeo", []string{"--format"}); err == nil {
		t.Error("--format is daemon-managed for the codearts family and must stay blocked")
	}
	filtered := FilterLaunchPrefix("codefreeo", []string{"--format", "text"}, nil)
	for _, arg := range filtered {
		if arg == "--format" {
			t.Error("launch prefix must drop the family-blocked --format flag")
		}
	}
}

func TestCodefreeoModelDiscoveryMissingBinaryDegradesToEmpty(t *testing.T) {
	models, err := discoverCodefreeoModels(context.Background(), NewCommand("codefree-o-definitely-missing-xyz", nil))
	if err != nil {
		t.Fatalf("missing binary must degrade to manual entry, got error: %v", err)
	}
	if len(models) != 0 {
		t.Fatalf("models = %+v, want empty", models)
	}
}