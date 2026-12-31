package handler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/multica-ai/multica/server/pkg/protocol"
)

// One-click CLI configuration for runtime hosts.
//
// A runtime host can ship several CLIs. The registry below describes which
// ones the UI can configure through the credential gateway; a CLI already
// wired natively into the runtime (codefree-o) is listed as built-in and
// read-only. The user's per-CLI selection is stored in runtime_host_cli_config
// (keyed by user_id + cli) and delivered on the runtime-host daemon's next
// heartbeat (version > applied_version): the daemon writes the selection file
// and runs that CLI's helper shipped in the runtime image, then reports the
// applied version back. Bootstrapping a fresh runtime-host container resets
// applied_version so the saved selection is replayed into its empty filesystem.
// Nothing is executed in the container from the server side, and no virtual
// key ever reaches the server.

const (
	cliConfigOpencode             = "opencode"
	cliConfigCodefreeO            = "codefree-o"
	cliConfigDefault              = cliConfigOpencode
	opencodeConfigMaxModels       = 16
	opencodeConfigMaxMCPs         = 64
	opencodeConfigMaxBody         = 128 << 10
	opencodeConfigMaxErrText      = 500
	opencodeConfigResultPath      = "/admin/mcp-catalog"
	cliConfigMaxCustomProviders   = 8
	cliConfigMaxProviderModels    = 32
	cliConfigMaxProviderLabel     = 64
	cliConfigMaxProviderBaseURL   = 512
	cliConfigMaxProviderAPIKey    = 1024
	cliConfigMaxProviderModelName = 128
	cliConfigReservedProviderID   = "multica-gateway"
	customProviderModelsMaxBody   = 8 << 10
	customProviderModelsMaxResult = 1 << 20
	customProviderModelsTimeout   = 15 * time.Second
)

var cliCustomProviderNamePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,31}$`)

type cliConfigDescriptor struct {
	Configurable bool
	Builtin      bool
}

// Adding a new configurable CLI requires: an entry here, an adapter in the
// daemon's CLI helper registry, and the helper script in the runtime image.
var cliConfigRegistry = map[string]cliConfigDescriptor{
	cliConfigOpencode:  {Configurable: true},
	cliConfigCodefreeO: {Configurable: false, Builtin: true},
}

// cliConfigCapabilities maps a configurable CLI to the daemon capability that
// proves the runtime host image actually ships that CLI and its config helper.
var cliConfigCapabilities = map[string]string{
	cliConfigOpencode: protocol.DaemonCapabilityConfigurableCLIOpencodeV1,
}

type cliConfigCLIOption struct {
	ID           string `json:"id"`
	Configurable bool   `json:"configurable"`
	Builtin      bool   `json:"builtin"`
}

// cliConfigOptionsFor advertises only CLIs the runtime host actually has.
// Built-in CLIs are always listed; configurable ones require the host daemon
// to have reported the matching capability during registration.
func cliConfigOptionsFor(caps map[string]bool) []cliConfigCLIOption {
	ids := []string{cliConfigOpencode, cliConfigCodefreeO}
	out := make([]cliConfigCLIOption, 0, len(ids))
	for _, id := range ids {
		d := cliConfigRegistry[id]
		if d.Configurable && !caps[cliConfigCapabilities[id]] {
			continue
		}
		out = append(out, cliConfigCLIOption{ID: id, Configurable: d.Configurable, Builtin: d.Builtin})
	}
	return out
}

// runtimeHostCLICapabilities reads the capabilities advertised by the caller's
// active runtime host daemon. Existing hosts keep the image they were created
// with even after MULTICA_RUNTIME_HOST_IMAGE changes, so the configured image
// tag is not proof of what is installed inside a particular host container.
func (h *Handler) runtimeHostCLICapabilities(ctx context.Context, userID pgtype.UUID) (map[string]bool, error) {
	if h.DB == nil {
		return map[string]bool{}, nil
	}
	var raw []byte
	err := h.DB.QueryRow(ctx, `
		SELECT COALESCE(r.metadata->'capabilities', '[]'::jsonb)
		FROM agent_runtime r
		JOIN runtime_host h
		  ON h.user_id = $1 AND h.daemon_id = r.daemon_id AND h.status = 'active'
		WHERE r.owner_id = $1
		ORDER BY r.last_seen_at DESC
		LIMIT 1`, userID).Scan(&raw)
	if errors.Is(err, pgx.ErrNoRows) {
		return map[string]bool{}, nil
	}
	if err != nil {
		return nil, err
	}
	var caps []string
	if err := json.Unmarshal(raw, &caps); err != nil {
		return nil, fmt.Errorf("parse runtime capabilities: %w", err)
	}
	out := make(map[string]bool, len(caps))
	for _, c := range caps {
		out[c] = true
	}
	return out, nil
}

func resolveCLIConfigID(raw string) (string, bool) {
	if raw == "" {
		raw = cliConfigDefault
	}
	_, ok := cliConfigRegistry[raw]
	return raw, ok
}

func isConfigurableCLI(raw string) bool {
	id, ok := resolveCLIConfigID(raw)
	return ok && cliConfigRegistry[id].Configurable
}

var opencodeMCPKeyPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,63}$`)

// opencodeConfigSelection is the user-editable part of the configuration.
type opencodeConfigSelection struct {
	Models []string `json:"models"`
	Mcps   []string `json:"mcps"`
}

// opencodeConfigMCPOption is one selectable MCP server from the gateway
// catalog. Only slug/name leave the gateway: URLs and headers stay there.
type opencodeConfigMCPOption struct {
	Slug string `json:"slug"`
	Name string `json:"name"`
}

// cliCustomProviderModel is one model exposed by a user-defined provider.
type cliCustomProviderModel struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// cliCustomProvider is a user-defined OpenAI-compatible provider stored in
// runtime_host_cli_config.custom_providers. APIKey is write-only from the
// browser's point of view: the API returns cliCustomProviderView instead.
type cliCustomProvider struct {
	Name    string                   `json:"name"`
	Label   string                   `json:"label"`
	BaseURL string                   `json:"base_url"`
	APIKey  string                   `json:"api_key"`
	Models  []cliCustomProviderModel `json:"models"`
}

// cliCustomProviderView is the masked representation returned to the UI.
type cliCustomProviderView struct {
	Name       string                   `json:"name"`
	Label      string                   `json:"label"`
	BaseURL    string                   `json:"base_url"`
	HasAPIKey  bool                     `json:"has_api_key"`
	APIKeyMask string                   `json:"api_key_mask,omitempty"`
	Models     []cliCustomProviderModel `json:"models"`
}

func maskAPIKey(key string) string {
	if key == "" {
		return ""
	}
	if len(key) <= 8 {
		return "****"
	}
	return key[:3] + "..." + key[len(key)-4:]
}

func customProviderViews(in []cliCustomProvider) []cliCustomProviderView {
	out := make([]cliCustomProviderView, 0, len(in))
	for _, p := range in {
		models := p.Models
		if models == nil {
			models = []cliCustomProviderModel{}
		}
		out = append(out, cliCustomProviderView{
			Name:       p.Name,
			Label:      p.Label,
			BaseURL:    p.BaseURL,
			HasAPIKey:  p.APIKey != "",
			APIKeyMask: maskAPIKey(p.APIKey),
			Models:     models,
		})
	}
	return out
}

func parseCustomProviders(raw []byte) ([]cliCustomProvider, error) {
	if len(raw) == 0 {
		return []cliCustomProvider{}, nil
	}
	var out []cliCustomProvider
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, err
	}
	if out == nil {
		out = []cliCustomProvider{}
	}
	return out, nil
}

type opencodeConfigResponse struct {
	Enabled         bool                      `json:"enabled"`
	CLI             string                    `json:"cli"`
	AvailableCLIs   []cliConfigCLIOption      `json:"available_clis"`
	AvailableModel  []string                  `json:"available_models"`
	AvailableMCPs   []opencodeConfigMCPOption `json:"available_mcps"`
	Selection       opencodeConfigSelection   `json:"selection"`
	CustomProviders []cliCustomProviderView   `json:"custom_providers"`
	Version         int64                     `json:"version"`
	AppliedVersion  int64                     `json:"applied_version"`
	AppliedAt       string                    `json:"applied_at,omitempty"`
	LastError       string                    `json:"last_error"`
	CatalogError    string                    `json:"catalog_error,omitempty"`
	HostStatus      string                    `json:"host_status,omitempty"`
}

// gatewayCatalog is the server-side view of the gateway's /admin/mcp-catalog
// answer. Models is always present; CatalogError is set when the vendor MCP
// catalog could not be fetched (the gateway still answers 200 in that case).
type gatewayCatalog struct {
	Models  []string `json:"models"`
	Servers []struct {
		Slug string `json:"slug"`
		Name string `json:"name"`
	} `json:"servers"`
	CatalogError string `json:"catalog_error"`
	ModelsError  string `json:"models_error"`
}

// fetchGatewayCatalog asks the co-located credential gateway for the models
// and MCP servers available to a user. The gateway owns the virtual key <->
// user mapping (the server never persists the virtual key), so this is the
// only component that can resolve the vendor catalog for the UI.
func (h *Handler) fetchGatewayCatalog(ctx context.Context, userID string) (*gatewayCatalog, error) {
	p := h.RuntimeHosts
	if p == nil || p.GatewayURL == "" {
		return nil, errors.New("credential gateway is not configured")
	}
	callCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	endpoint := p.GatewayURL + opencodeConfigResultPath + "?user_id=" + url.QueryEscape(userID)
	req, err := http.NewRequestWithContext(callCtx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("X-Admin-Token", p.GatewayAdminToken)
	client := p.HTTPClient
	if client == nil {
		client = http.DefaultClient
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 256<<10))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("gateway catalog returned %d: %s", resp.StatusCode, dockerErrorMessage(body))
	}
	var cat gatewayCatalog
	if err := json.Unmarshal(body, &cat); err != nil {
		return nil, fmt.Errorf("parse gateway catalog: %w", err)
	}
	return &cat, nil
}

// loadOpencodeConfigRow reads the caller's saved selection. A missing row is
// the zero value (nothing applied yet), not an error.
func (h *Handler) loadOpencodeConfigRow(ctx context.Context, userID pgtype.UUID, cli string) (selection opencodeConfigSelection, customProviders []cliCustomProvider, version, appliedVersion int64, appliedAt pgtype.Timestamptz, lastError string, err error) {
	var rawProviders []byte
	err = h.DB.QueryRow(ctx, `
		SELECT models, mcps, custom_providers, version, applied_version, applied_at, last_error
		FROM runtime_host_cli_config
		WHERE user_id = $1 AND cli = $2`, userID, cli).
		Scan(&selection.Models, &selection.Mcps, &rawProviders, &version, &appliedVersion, &appliedAt, &lastError)
	if errors.Is(err, pgx.ErrNoRows) {
		return opencodeConfigSelection{Models: []string{}, Mcps: []string{}}, []cliCustomProvider{}, 0, 0, pgtype.Timestamptz{}, "", nil
	}
	if err != nil {
		return selection, nil, 0, 0, appliedAt, "", err
	}
	if selection.Models == nil {
		selection.Models = []string{}
	}
	if selection.Mcps == nil {
		selection.Mcps = []string{}
	}
	customProviders, err = parseCustomProviders(rawProviders)
	if err != nil {
		return selection, nil, 0, 0, appliedAt, "", fmt.Errorf("parse custom providers: %w", err)
	}
	return selection, customProviders, version, appliedVersion, appliedAt, lastError, nil
}

// runtimeHostStatusForUser returns the caller's runtime host status, or ""
// when no host has been provisioned yet.
func (h *Handler) runtimeHostStatusForUser(ctx context.Context, userID pgtype.UUID) string {
	var status string
	err := h.DB.QueryRow(ctx, `
		SELECT status FROM runtime_host
		WHERE user_id = $1 ORDER BY created_at ASC LIMIT 1`, userID).Scan(&status)
	if err != nil {
		return ""
	}
	return status
}

func (h *Handler) opencodeConfigPayload(ctx context.Context, userID pgtype.UUID, cli string) (opencodeConfigResponse, error) {
	selection, customProviders, version, appliedVersion, appliedAt, lastError, err := h.loadOpencodeConfigRow(ctx, userID, cli)
	if err != nil {
		return opencodeConfigResponse{}, err
	}
	caps, err := h.runtimeHostCLICapabilities(ctx, userID)
	if err != nil {
		slog.Warn("cli config: runtime capabilities unavailable", "user_id", uuidToString(userID), "error", err)
		caps = map[string]bool{}
	}
	out := opencodeConfigResponse{
		Enabled:         true,
		CLI:             cli,
		AvailableCLIs:   cliConfigOptionsFor(caps),
		AvailableModel:  []string{},
		AvailableMCPs:   []opencodeConfigMCPOption{},
		Selection:       selection,
		CustomProviders: customProviderViews(customProviders),
		Version:         version,
		AppliedVersion:  appliedVersion,
		LastError:       lastError,
		HostStatus:      h.runtimeHostStatusForUser(ctx, userID),
	}
	if appliedAt.Valid {
		out.AppliedAt = appliedAt.Time.UTC().Format(time.RFC3339)
	}
	cat, catErr := h.fetchGatewayCatalog(ctx, uuidToString(userID))
	if catErr != nil {
		slog.Warn("cli config: gateway catalog unavailable", "user_id", uuidToString(userID), "error", catErr)
		out.CatalogError = "catalog unavailable: " + catErr.Error()
		return out, nil
	}
	if len(cat.Models) > 0 {
		out.AvailableModel = cat.Models
	}
	for _, s := range cat.Servers {
		out.AvailableMCPs = append(out.AvailableMCPs, opencodeConfigMCPOption{Slug: s.Slug, Name: s.Name})
	}
	if cat.CatalogError != "" {
		out.CatalogError = cat.CatalogError
	}
	if cat.ModelsError != "" {
		if out.CatalogError != "" {
			out.CatalogError += "; "
		}
		out.CatalogError += "models unavailable: " + cat.ModelsError
	}
	return out, nil
}

func cliConfigDisabledResponse(cli string) opencodeConfigResponse {
	return opencodeConfigResponse{
		Enabled:         false,
		CLI:             cli,
		AvailableCLIs:   cliConfigOptionsFor(nil),
		AvailableModel:  []string{},
		AvailableMCPs:   []opencodeConfigMCPOption{},
		Selection:       opencodeConfigSelection{Models: []string{}, Mcps: []string{}},
		CustomProviders: []cliCustomProviderView{},
	}
}

// GetMyOpencodeConfig returns the available CLIs, the selectable catalog for
// the requested CLI, and how far the runtime host has applied the selection.
func (h *Handler) GetMyOpencodeConfig(w http.ResponseWriter, r *http.Request) {
	userID, ok := requireUserID(w, r)
	if !ok {
		return
	}
	cli, valid := resolveCLIConfigID(r.URL.Query().Get("cli"))
	if !valid {
		writeError(w, http.StatusBadRequest, "unknown cli")
		return
	}
	if h.RuntimeHosts == nil || h.RuntimeHosts.GatewayURL == "" || h.DB == nil {
		writeJSON(w, http.StatusOK, cliConfigDisabledResponse(cli))
		return
	}
	out, err := h.opencodeConfigPayload(r.Context(), parseUUID(userID), cli)
	if err != nil {
		slog.Warn("load cli config failed", "user_id", userID, "error", err)
		writeError(w, http.StatusInternalServerError, "failed to load CLI configuration")
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func normalizeOpencodeSelection(in opencodeConfigSelection) opencodeConfigSelection {
	seen := map[string]bool{}
	models := make([]string, 0, len(in.Models))
	for _, m := range in.Models {
		m = strings.TrimSpace(m)
		if m == "" || seen["m:"+m] {
			continue
		}
		seen["m:"+m] = true
		models = append(models, m)
	}
	mcps := make([]string, 0, len(in.Mcps))
	for _, m := range in.Mcps {
		m = strings.TrimSpace(m)
		if m == "" || seen["s:"+m] {
			continue
		}
		seen["s:"+m] = true
		mcps = append(mcps, m)
	}
	return opencodeConfigSelection{Models: models, Mcps: mcps}
}

// validateOpencodeSelection checks shape and membership against the live
// gateway catalog. A model/MCP the gateway does not offer is rejected rather
// than silently stored: the daemon helper would fail on an unknown slug.
func validateOpencodeSelection(sel opencodeConfigSelection, cat *gatewayCatalog) error {
	if len(sel.Models) > opencodeConfigMaxModels {
		return fmt.Errorf("at most %d models can be selected", opencodeConfigMaxModels)
	}
	if len(sel.Mcps) > opencodeConfigMaxMCPs {
		return fmt.Errorf("at most %d MCP servers can be selected", opencodeConfigMaxMCPs)
	}
	allowedModels := make(map[string]bool, len(cat.Models))
	for _, m := range cat.Models {
		allowedModels[m] = true
	}
	for _, m := range sel.Models {
		if !allowedModels[m] {
			return fmt.Errorf("unknown model: %s", m)
		}
	}
	allowedMCPs := make(map[string]bool, len(cat.Servers))
	for _, s := range cat.Servers {
		allowedMCPs[s.Slug] = true
	}
	for _, slug := range sel.Mcps {
		if !opencodeMCPKeyPattern.MatchString(slug) {
			return fmt.Errorf("invalid mcp server key: %s", slug)
		}
		if len(cat.Servers) > 0 && !allowedMCPs[slug] {
			return fmt.Errorf("unknown mcp server: %s", slug)
		}
	}
	return nil
}

func normalizeCustomProviders(in []cliCustomProvider) []cliCustomProvider {
	out := make([]cliCustomProvider, 0, len(in))
	for _, p := range in {
		models := make([]cliCustomProviderModel, 0, len(p.Models))
		seen := map[string]bool{}
		for _, m := range p.Models {
			id := strings.TrimSpace(m.ID)
			if id == "" || seen[id] {
				continue
			}
			seen[id] = true
			models = append(models, cliCustomProviderModel{ID: id, Name: strings.TrimSpace(m.Name)})
		}
		out = append(out, cliCustomProvider{
			Name:    strings.TrimSpace(p.Name),
			Label:   strings.TrimSpace(p.Label),
			BaseURL: strings.TrimSpace(p.BaseURL),
			APIKey:  strings.TrimSpace(p.APIKey),
			Models:  models,
		})
	}
	return out
}

// validateCustomProviders checks shape only: custom providers are user-owned
// endpoints, so there is no server-side catalog to validate them against.
func validateCustomProviders(providers []cliCustomProvider) error {
	if len(providers) > cliConfigMaxCustomProviders {
		return fmt.Errorf("at most %d custom providers can be added", cliConfigMaxCustomProviders)
	}
	seen := map[string]bool{}
	for _, p := range providers {
		if !cliCustomProviderNamePattern.MatchString(p.Name) {
			return fmt.Errorf("invalid custom provider name: %s", p.Name)
		}
		if p.Name == cliConfigReservedProviderID {
			return fmt.Errorf("custom provider name is reserved: %s", p.Name)
		}
		if seen[p.Name] {
			return fmt.Errorf("duplicate custom provider name: %s", p.Name)
		}
		seen[p.Name] = true
		if len(p.Label) > cliConfigMaxProviderLabel {
			return fmt.Errorf("custom provider label too long: %s", p.Name)
		}
		if len(p.BaseURL) == 0 || len(p.BaseURL) > cliConfigMaxProviderBaseURL {
			return fmt.Errorf("invalid base_url for custom provider: %s", p.Name)
		}
		u, err := url.Parse(p.BaseURL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return fmt.Errorf("base_url must be an http(s) URL: %s", p.Name)
		}
		if len(p.APIKey) > cliConfigMaxProviderAPIKey {
			return fmt.Errorf("api_key too long for custom provider: %s", p.Name)
		}
		if len(p.Models) == 0 {
			return fmt.Errorf("custom provider needs at least one model: %s", p.Name)
		}
		if len(p.Models) > cliConfigMaxProviderModels {
			return fmt.Errorf("at most %d models per custom provider", cliConfigMaxProviderModels)
		}
		for _, m := range p.Models {
			if len(m.ID) > cliConfigMaxProviderModelName || len(m.Name) > cliConfigMaxProviderModelName {
				return fmt.Errorf("model name too long for custom provider: %s", p.Name)
			}
		}
	}
	return nil
}

// mergeCustomProviderKeys keeps the stored api_key when the UI submits an
// existing provider with an empty api_key (the GET response only carries a
// mask, so an untouched key field arrives empty).
func mergeCustomProviderKeys(in, existing []cliCustomProvider) []cliCustomProvider {
	keys := make(map[string]string, len(existing))
	for _, p := range existing {
		keys[p.Name] = p.APIKey
	}
	out := make([]cliCustomProvider, 0, len(in))
	for _, p := range in {
		if p.APIKey == "" {
			if key, ok := keys[p.Name]; ok {
				p.APIKey = key
			}
		}
		out = append(out, p)
	}
	return out
}

func decodeOpencodeSelection(r *http.Request) (string, opencodeConfigSelection, []cliCustomProvider, error) {
	var in struct {
		CLI string `json:"cli"`
		opencodeConfigSelection
		CustomProviders []cliCustomProvider `json:"custom_providers"`
	}
	dec := json.NewDecoder(io.LimitReader(r.Body, opencodeConfigMaxBody))
	if err := dec.Decode(&in); err != nil {
		return "", in.opencodeConfigSelection, nil, err
	}
	cli := in.CLI
	if cli == "" {
		cli = r.URL.Query().Get("cli")
	}
	if cli == "" {
		cli = cliConfigDefault
	}
	return cli, normalizeOpencodeSelection(in.opencodeConfigSelection), normalizeCustomProviders(in.CustomProviders), nil
}

// UpdateMyOpencodeConfig saves one CLI's selection and bumps its version. The
// runtime-host daemon picks it up on its next heartbeat.
func (h *Handler) UpdateMyOpencodeConfig(w http.ResponseWriter, r *http.Request) {
	userID, ok := requireUserID(w, r)
	if !ok {
		return
	}
	if h.RuntimeHosts == nil || h.RuntimeHosts.GatewayURL == "" || h.DB == nil {
		writeError(w, http.StatusNotFound, "runtime host provisioning is not enabled")
		return
	}
	cli, sel, providers, err := decodeOpencodeSelection(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if !isConfigurableCLI(cli) {
		writeError(w, http.StatusBadRequest, "unknown or read-only cli: "+cli)
		return
	}
	cat, err := h.fetchGatewayCatalog(r.Context(), userID)
	if err != nil {
		writeError(w, http.StatusBadGateway, "gateway catalog unavailable: "+err.Error())
		return
	}
	if err := validateOpencodeSelection(sel, cat); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := validateCustomProviders(providers); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	uid := parseUUID(userID)
	_, existingProviders, _, _, _, _, err := h.loadOpencodeConfigRow(r.Context(), uid, cli)
	if err != nil {
		slog.Warn("load cli config failed", "user_id", userID, "cli", cli, "error", err)
		writeError(w, http.StatusInternalServerError, "failed to load CLI configuration")
		return
	}
	providers = mergeCustomProviderKeys(providers, existingProviders)
	providersJSON, err := json.Marshal(providers)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to save CLI configuration")
		return
	}
	if _, err := h.DB.Exec(r.Context(), `
		INSERT INTO runtime_host_cli_config (user_id, cli, models, mcps, custom_providers, version, updated_at)
		VALUES ($1, $2, $3, $4, $5, 1, now())
		ON CONFLICT (user_id, cli) DO UPDATE SET
			models = EXCLUDED.models,
			mcps = EXCLUDED.mcps,
			custom_providers = EXCLUDED.custom_providers,
			version = runtime_host_cli_config.version + 1,
			last_error = '',
			updated_at = now()`, uid, cli, sel.Models, sel.Mcps, providersJSON); err != nil {
		slog.Warn("save cli config failed", "user_id", userID, "cli", cli, "error", err)
		writeError(w, http.StatusInternalServerError, "failed to save CLI configuration")
		return
	}
	out, err := h.opencodeConfigPayload(r.Context(), uid, cli)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to load CLI configuration")
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// RevokeMyOpencodeConfig clears one CLI's selection (bumps the version with
// empty lists): the daemon removes only the entries the helper wrote.
func (h *Handler) RevokeMyOpencodeConfig(w http.ResponseWriter, r *http.Request) {
	userID, ok := requireUserID(w, r)
	if !ok {
		return
	}
	if h.RuntimeHosts == nil || h.RuntimeHosts.GatewayURL == "" || h.DB == nil {
		writeError(w, http.StatusNotFound, "runtime host provisioning is not enabled")
		return
	}
	cli, valid := resolveCLIConfigID(r.URL.Query().Get("cli"))
	if !valid || !isConfigurableCLI(cli) {
		writeError(w, http.StatusBadRequest, "unknown or read-only cli: "+r.URL.Query().Get("cli"))
		return
	}
	uid := parseUUID(userID)
	if _, err := h.DB.Exec(r.Context(), `
		INSERT INTO runtime_host_cli_config (user_id, cli, models, mcps, custom_providers, version, updated_at)
		VALUES ($1, $2, '{}', '{}', '[]'::jsonb, 1, now())
		ON CONFLICT (user_id, cli) DO UPDATE SET
			models = '{}',
			mcps = '{}',
			custom_providers = '[]'::jsonb,
			version = runtime_host_cli_config.version + 1,
			last_error = '',
			updated_at = now()`, uid, cli); err != nil {
		slog.Warn("revoke cli config failed", "user_id", userID, "cli", cli, "error", err)
		writeError(w, http.StatusInternalServerError, "failed to revoke CLI configuration")
		return
	}
	out, err := h.opencodeConfigPayload(r.Context(), uid, cli)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to load CLI configuration")
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// ---------------------------------------------------------------------------
// Daemon delivery + result report.
// ---------------------------------------------------------------------------

// attachPendingOpencodeConfig fills PendingCliConfig on a heartbeat ack
// when the runtime belongs to an active runtime host whose daemon pinned id
// matches and the user's saved version has not been confirmed yet. The join
// keeps the check to one query keyed by the runtime's primary key, and a
// non-host daemon (local CLI) never receives the pending action.
func (h *Handler) attachPendingOpencodeConfig(ctx context.Context, ack *protocol.DaemonHeartbeatAckPayload, runtimeID string) {
	h.attachPendingCliConfig(ctx, ack, runtimeID, cliConfigDefault)
}

func (h *Handler) attachPendingCliConfig(ctx context.Context, ack *protocol.DaemonHeartbeatAckPayload, runtimeID, cli string) {
	if ack == nil || h.DB == nil || runtimeID == "" || !isConfigurableCLI(cli) {
		return
	}
	runtimeUUID, err := parseUUIDString(runtimeID)
	if err != nil {
		return
	}
	var version int64
	var models, mcps []string
	var rawProviders []byte
	err = h.DB.QueryRow(ctx, `
		SELECT c.version, c.models, c.mcps, c.custom_providers
		FROM agent_runtime r
		JOIN runtime_host h
		  ON h.user_id = r.owner_id AND h.daemon_id = r.daemon_id AND h.status = 'active'
		JOIN runtime_host_cli_config c
		  ON c.user_id = r.owner_id AND c.cli = $2
		WHERE r.id = $1 AND c.version > c.applied_version
		  AND (r.metadata->'capabilities') @> to_jsonb($3::text)`, runtimeUUID, cli, cliConfigCapabilities[cli]).
		Scan(&version, &models, &mcps, &rawProviders)
	if err != nil {
		if !errors.Is(err, pgx.ErrNoRows) {
			slog.Debug("cli config pending lookup failed", "runtime_id", runtimeID, "cli", cli, "error", err)
		}
		return
	}
	if models == nil {
		models = []string{}
	}
	if mcps == nil {
		mcps = []string{}
	}
	providers, err := parseCustomProviders(rawProviders)
	if err != nil {
		slog.Warn("cli config: invalid stored custom providers", "runtime_id", runtimeID, "cli", cli, "error", err)
		return
	}
	pendingProviders := make([]protocol.DaemonCliCustomProvider, 0, len(providers))
	for _, p := range providers {
		models := make([]protocol.DaemonCliCustomModel, 0, len(p.Models))
		for _, m := range p.Models {
			models = append(models, protocol.DaemonCliCustomModel{ID: m.ID, Name: m.Name})
		}
		pendingProviders = append(pendingProviders, protocol.DaemonCliCustomProvider{
			Name:    p.Name,
			Label:   p.Label,
			BaseURL: p.BaseURL,
			APIKey:  p.APIKey,
			Models:  models,
		})
	}
	ack.PendingCliConfig = &protocol.DaemonHeartbeatPendingCliConfig{
		Cli:             cli,
		Version:         version,
		Models:          models,
		Mcps:            mcps,
		CustomProviders: pendingProviders,
	}
}

type opencodeConfigResultRequest struct {
	CLI     string `json:"cli"`
	Version int64  `json:"version"`
	OK      bool   `json:"ok"`
	Error   string `json:"error"`
}

// ReportOpencodeConfigResult records the runtime-host daemon's outcome for one
// version. A failed apply leaves applied_version untouched so the pending
// action repeats (the daemon paces retries) and stores the error for the UI;
// a successful apply confirms the version and clears the error. Reports older
// than the current version are ignored for the error field so a stale failure
// cannot clobber a newer save's state.
func (h *Handler) ReportOpencodeConfigResult(w http.ResponseWriter, r *http.Request) {
	rt, ok := h.requireDaemonRuntimeAccess(w, r, chi.URLParam(r, "runtimeId"))
	if !ok {
		return
	}
	if h.DB == nil {
		writeError(w, http.StatusNotFound, "runtime host provisioning is not enabled")
		return
	}
	var req opencodeConfigResultRequest
	dec := json.NewDecoder(io.LimitReader(r.Body, 8<<10))
	if err := dec.Decode(&req); err != nil || req.Version <= 0 {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	cli, valid := resolveCLIConfigID(req.CLI)
	if !valid {
		writeError(w, http.StatusBadRequest, "unknown cli")
		return
	}
	errText := strings.TrimSpace(req.Error)
	if len(errText) > opencodeConfigMaxErrText {
		errText = errText[:opencodeConfigMaxErrText]
	}
	if req.OK {
		errText = ""
	} else if errText == "" {
		errText = "the host could not apply the CLI configuration"
	}
	tag, err := h.DB.Exec(r.Context(), `
		UPDATE runtime_host_cli_config SET
			applied_version = CASE WHEN $4 THEN GREATEST(applied_version, $3) ELSE applied_version END,
			applied_at = CASE WHEN $4 THEN now() ELSE applied_at END,
			last_error = CASE WHEN $4 THEN '' WHEN version = $3 THEN $5 ELSE last_error END
		WHERE user_id = $1 AND cli = $2 AND version >= $3`,
		rt.OwnerID, cli, req.Version, req.OK, errText)
	if err != nil {
		slog.Warn("record cli config result failed", "user_id", uuidToString(rt.OwnerID), "cli", cli, "error", err)
		writeError(w, http.StatusInternalServerError, "failed to record the CLI configuration result")
		return
	}
	if tag.RowsAffected() == 0 {
		// No saved selection for this owner (or a report for a version that no
		// longer exists). Not an error for the daemon: it can forget the action.
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true, "ignored": true})
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// customProviderModelsRequest is sent by the Settings UI's "Fetch models"
// button. It proxies GET <base_url>/models server-side so the browser neither
// needs CORS access nor exposes the user's API key to cross-origin endpoints.
type customProviderModelsRequest struct {
	BaseURL      string `json:"base_url"`
	APIKey       string `json:"api_key"`
	ProviderName string `json:"provider_name"`
	CLI          string `json:"cli"`
}

type customProviderModelsResponse struct {
	Models    []cliCustomProviderModel `json:"models"`
	Truncated bool                     `json:"truncated,omitempty"`
}

// blockedProviderHost blocks loopback/link-local/metadata targets while still
// allowing private LAN endpoints (common for self-hosted model gateways).
func blockedProviderHost(host string) bool {
	h := strings.ToLower(strings.Trim(host, "[]"))
	if h == "localhost" || h == "metadata.google.internal" {
		return true
	}
	ip := net.ParseIP(h)
	if ip == nil {
		return false
	}
	return ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsUnspecified()
}

func parseCustomProviderModelIDs(raw []json.RawMessage) []cliCustomProviderModel {
	out := make([]cliCustomProviderModel, 0, len(raw))
	seen := map[string]bool{}
	for _, item := range raw {
		var id, name string
		if err := json.Unmarshal(item, &id); err == nil {
			// OpenAI-compatible providers usually return objects; accept bare strings too.
		} else {
			var obj struct {
				ID          string `json:"id"`
				Name        string `json:"name"`
				DisplayName string `json:"display_name"`
			}
			if err := json.Unmarshal(item, &obj); err != nil {
				continue
			}
			id, name = obj.ID, obj.Name
			if name == "" {
				name = obj.DisplayName
			}
		}
		id = strings.TrimSpace(id)
		name = strings.TrimSpace(name)
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, cliCustomProviderModel{ID: id, Name: name})
	}
	return out
}

// FetchCustomProviderModels queries an OpenAI-compatible /models endpoint and
// returns the model IDs for the Settings UI to fill into the provider form.
// When api_key is blank and provider_name is set, the stored key is reused.
func (h *Handler) FetchCustomProviderModels(w http.ResponseWriter, r *http.Request) {
	userID, ok := requireUserID(w, r)
	if !ok {
		return
	}
	var in customProviderModelsRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, customProviderModelsMaxBody)).Decode(&in); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	base := strings.TrimSpace(in.BaseURL)
	apiKey := strings.TrimSpace(in.APIKey)

	if h.DB != nil && in.ProviderName != "" && (base == "" || apiKey == "") {
		cli := strings.TrimSpace(in.CLI)
		if cli == "" {
			cli = cliConfigDefault
		}
		_, saved, _, _, _, _, err := h.loadOpencodeConfigRow(r.Context(), parseUUID(userID), cli)
		if err == nil {
			for _, p := range saved {
				if p.Name != in.ProviderName {
					continue
				}
				if base == "" {
					base = p.BaseURL
				}
				if apiKey == "" {
					apiKey = p.APIKey
				}
				break
			}
		}
	}

	if base == "" || len(base) > cliConfigMaxProviderBaseURL {
		writeError(w, http.StatusBadRequest, "invalid base_url")
		return
	}
	if len(apiKey) > cliConfigMaxProviderAPIKey {
		writeError(w, http.StatusBadRequest, "api_key too long")
		return
	}
	u, err := url.Parse(base)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		writeError(w, http.StatusBadRequest, "base_url must be an http(s) URL")
		return
	}
	if blockedProviderHost(u.Hostname()) {
		writeError(w, http.StatusBadRequest, "base_url host is not allowed")
		return
	}

	modelsURL := *u
	modelsURL.Path = strings.TrimRight(u.Path, "/")
	if !strings.HasSuffix(modelsURL.Path, "/models") {
		modelsURL.Path += "/models"
	}
	req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, modelsURL.String(), nil)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid models URL")
		return
	}
	req.Header.Set("Accept", "application/json")
	if apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}
	client := &http.Client{
		Timeout: customProviderModelsTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	resp, err := client.Do(req)
	if err != nil {
		writeError(w, http.StatusBadGateway, "failed to reach the provider's models endpoint")
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		detail, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		msg := strings.TrimSpace(string(detail))
		if len(msg) > 300 {
			msg = msg[:300]
		}
		writeError(w, http.StatusBadGateway, fmt.Sprintf("upstream returned %d: %s", resp.StatusCode, msg))
		return
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, customProviderModelsMaxResult))
	if err != nil {
		writeError(w, http.StatusBadGateway, "failed to read the models response")
		return
	}
	var payload struct {
		Data   []json.RawMessage `json:"data"`
		Models []json.RawMessage `json:"models"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		writeError(w, http.StatusBadGateway, "provider returned invalid JSON for /models")
		return
	}
	items := payload.Data
	if len(items) == 0 {
		items = payload.Models
	}
	models := parseCustomProviderModelIDs(items)
	if len(models) == 0 {
		writeError(w, http.StatusBadGateway, "provider returned no models")
		return
	}
	out := customProviderModelsResponse{Models: models}
	if len(models) > cliConfigMaxProviderModels {
		out.Models = models[:cliConfigMaxProviderModels]
		out.Truncated = true
	}
	writeJSON(w, http.StatusOK, out)
}
