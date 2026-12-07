package agent

import (
	"context"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// codefree-o (srdcloud CodeFree) is a built-in runtime identity on the
// CodeArts protocol family — see its descriptor in builtin_runtimes.go.
// This file owns only the launch-identity differences from CodeArts; the
// event-stream adapter, cancellation handling, and MCP injection are shared
// with the family backend in codearts.go.

// buildCodefreeoEnv builds the child environment for codefree-o. Unlike
// CodeArts — whose official batch launcher exports SCENARIO / KERNEL_* /
// OPENCODE_CONFIG_FILE and whose daemon bypass must reproduce them — the
// official codefree-o npm shim (`codefree-o.cmd`) exports nothing and execs
// the native binary directly. Inheriting the CodeArts launcher defaults
// would point codefree-o at ~/.codeartsdoer config it never reads, so the
// environment here is the daemon's own plus agent custom_env, which wins
// over the inherited values just like every other backend contract.
func buildCodefreeoEnv(extra map[string]string) []string {
	return mergeEnv(os.Environ(), extra)
}

// codefreeoShimTargetRe extracts the native executable an npm-generated
// codefree-o.cmd launches. The shim body is:
//
//	"%dp0%\node_modules\@srdcloud\codefree-o\bin\codefree-o.exe"   %*
//
// so the target is whatever quoted %dp0%-relative path ends in .exe.
var codefreeoShimTargetRe = regexp.MustCompile(`(?i)%dp0%\\([^"\r\n]+?\.exe)`)

// resolveCodefreeoNativeFromShim returns the native executable the Windows
// npm shim points at, so the daemon can bypass the .cmd layer (cmd.exe
// truncates long command lines and complicates process-group cancellation,
// the same reasons resolveCodeArtsNativeFromShim exists). The layout differs
// from CodeArts's beside-the-shim bin\codearts.exe: npm installs the binary
// under node_modules, and the shim records the relative path. statFn is
// injectable for tests, mirroring the CodeArts resolver's contract.
func resolveCodefreeoNativeFromShim(shimPath string, statFn func(string) (os.FileInfo, error)) string {
	if !strings.EqualFold(filepath.Base(shimPath), "codefree-o.cmd") {
		return ""
	}
	raw, err := os.ReadFile(shimPath)
	if err != nil {
		return ""
	}
	m := codefreeoShimTargetRe.FindSubmatch(raw)
	if m == nil {
		return ""
	}
	candidate := filepath.Join(filepath.Dir(shimPath), string(m[1]))
	if _, err := statFn(candidate); err != nil {
		return ""
	}
	return candidate
}

// discoverCodefreeoModels enumerates the model catalog through codefree-o's
// own `models` command. The output shape matches the OpenCode-derived
// catalog the CodeArts family parser already reads (verified against
// codefree-o 1.12.0); only the launch identity — default command, shim
// resolution, environment — differs, so discovery delegates to the shared
// parameterized implementation.
func discoverCodefreeoModels(ctx context.Context, runtimeCmd Command) ([]Model, error) {
	return discoverCodefreeoModelsWithin(ctx, runtimeCmd, 15*time.Second)
}

func discoverCodefreeoModelsWithin(ctx context.Context, runtimeCmd Command, attemptTimeout time.Duration) ([]Model, error) {
	return discoverCodeArtsModelsWithinOpts(ctx, runtimeCmd, attemptTimeout, codeArtsDiscoveryOpts{
		defaultCommand: "codefree-o",
		buildEnv:       buildCodefreeoEnv,
		resolveNative:  resolveCodefreeoNativeFromShim,
	})
}