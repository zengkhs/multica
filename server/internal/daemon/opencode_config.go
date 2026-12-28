package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/multica-ai/multica/server/pkg/protocol"
)

// One-click CLI configuration on runtime-host daemons.
//
// A runtime host can ship several CLIs. Each configurable CLI has an adapter
// here: the helper script baked into the image and the selection file path it
// reads. The server owns the user's per-CLI selection (models + MCP slugs) and
// sends it on the runtime-host heartbeat; the daemon only writes the selection
// file and invokes that CLI's helper, which reads the container's virtual key
// from host-env.json. No server-side exec into the container and no virtual
// key on the server.

const (
	cliConfigDefault      = "opencode"
	opencodeHelperPath    = "/usr/local/lib/multica-host/opencode-config.mjs"
	opencodeConfigTimeout = 90 * time.Second
	opencodeMaxErrText    = 500
)

type cliConfigAdapter struct {
	helper        string
	selectionFile string // relative to home
}

// Adding a new configurable CLI = one adapter entry + its helper in the
// runtime-host image + the matching server-side registry entry.
var cliConfigAdapters = map[string]cliConfigAdapter{
	cliConfigDefault: {
		helper:        opencodeHelperPath,
		selectionFile: filepath.Join(".multica", "opencode-selection.json"),
	},
}

// configurableCLICapabilities advertises only the CLIs actually installed in
// this runtime host image (both the CLI binary and its config helper). An
// older host image without opencode must not claim opencode is configurable.
var configurableCLICapabilities = sync.OnceValue(func() []string {
	if _, err := exec.LookPath(cliConfigDefault); err != nil {
		return nil
	}
	if _, err := os.Stat(opencodeHelperPath); err != nil {
		return nil
	}
	return []string{protocol.DaemonCapabilityConfigurableCLIOpencodeV1}
})

func cliConfigApply(
	ctx context.Context,
	home, helper, selectionRel string,
	pending protocol.DaemonHeartbeatPendingCliConfig,
	run func(context.Context, string, ...string) ([]byte, error),
) error {
	if helper == "" {
		return fmt.Errorf("unsupported cli: %s", pending.Cli)
	}
	if _, err := os.Stat(helper); err != nil {
		return fmt.Errorf("CLI config helper unavailable: %w", err)
	}
	models := pending.Models
	if models == nil {
		models = []string{}
	}
	mcps := pending.Mcps
	if mcps == nil {
		mcps = []string{}
	}
	customProviders := pending.CustomProviders
	if customProviders == nil {
		customProviders = []protocol.DaemonCliCustomProvider{}
	}
	sel, err := json.Marshal(struct {
		Version         int64                              `json:"version"`
		Models          []string                           `json:"models"`
		Mcps            []string                           `json:"mcps"`
		CustomProviders []protocol.DaemonCliCustomProvider `json:"custom_providers"`
	}{Version: pending.Version, Models: models, Mcps: mcps, CustomProviders: customProviders})
	if err != nil {
		return err
	}
	dir := filepath.Join(home, ".multica")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	selectionFile := filepath.Join(home, selectionRel)
	tmp := selectionFile + ".tmp-" + strconv.Itoa(os.Getpid())
	if err := os.WriteFile(tmp, append(sel, '\n'), 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, selectionFile); err != nil {
		os.Remove(tmp)
		return err
	}
	mode := "apply"
	if len(models) == 0 && len(mcps) == 0 && len(customProviders) == 0 {
		mode = "revoke"
	}
	out, err := run(ctx, "node", helper, mode)
	if err != nil {
		msg := strings.TrimSpace(string(out))
		if msg == "" {
			msg = err.Error()
		}
		limit := opencodeMaxErrText - len(fmt.Sprintf("cli-config %s (%s) failed: ", mode, pending.Cli))
		if limit < 0 {
			limit = 0
		}
		if len(msg) > limit {
			msg = msg[:limit]
		}
		return fmt.Errorf("cli-config %s (%s) failed: %s", mode, pending.Cli, msg)
	}
	return nil
}

func opencodeRunCommand(ctx context.Context, name string, args ...string) ([]byte, error) {
	return exec.CommandContext(ctx, name, args...).CombinedOutput()
}

// handleCliConfig applies one pending version for one CLI. Concurrent
// heartbeats for the same (runtime, cli, version) coalesce; a failed apply
// leaves applied_version untouched on the server so the next heartbeat retries.
func (d *Daemon) handleCliConfig(ctx context.Context, runtimeID string, pending protocol.DaemonHeartbeatPendingCliConfig) {
	if pending.Version <= 0 {
		return
	}
	cli := pending.Cli
	if cli == "" {
		cli = cliConfigDefault
	}
	key := runtimeID + ":" + cli + ":" + strconv.FormatInt(pending.Version, 10)
	if _, loaded := d.opencodeConfigInFlight.LoadOrStore(key, struct{}{}); loaded {
		return
	}
	defer d.opencodeConfigInFlight.Delete(key)

	adapter, ok := cliConfigAdapters[cli]
	if !ok {
		d.reportCliConfigResult(ctx, runtimeID, cli, pending.Version, fmt.Errorf("unsupported cli: %s", cli))
		return
	}
	home, err := os.UserHomeDir()
	if err != nil {
		d.reportCliConfigResult(ctx, runtimeID, cli, pending.Version, err)
		return
	}
	applyCtx, cancel := context.WithTimeout(d.daemonLifecycleCtx(), opencodeConfigTimeout)
	defer cancel()
	err = cliConfigApply(applyCtx, home, adapter.helper, adapter.selectionFile, pending, opencodeRunCommand)
	if err != nil {
		d.logger.Warn("cli config apply failed", "runtime_id", runtimeID, "cli", cli, "version", pending.Version, "error", err)
	} else {
		d.logger.Info("cli config applied", "runtime_id", runtimeID, "cli", cli, "version", pending.Version,
			"models", len(pending.Models), "mcps", len(pending.Mcps), "custom_providers", len(pending.CustomProviders))
	}
	d.reportCliConfigResult(ctx, runtimeID, cli, pending.Version, err)
}

func (d *Daemon) reportCliConfigResult(ctx context.Context, runtimeID, cli string, version int64, applyErr error) {
	if d.client == nil {
		return
	}
	req := map[string]any{"cli": cli, "version": version, "ok": applyErr == nil}
	if applyErr != nil {
		msg := applyErr.Error()
		if len(msg) > opencodeMaxErrText {
			msg = msg[:opencodeMaxErrText]
		}
		req["error"] = msg
	}
	if err := d.client.postJSON(ctx, fmt.Sprintf("/api/daemon/runtimes/%s/cli-config/result", runtimeID), req, nil); err != nil {
		d.logger.Warn("report cli config result failed", "runtime_id", runtimeID, "cli", cli, "version", version, "error", err)
	}
}
