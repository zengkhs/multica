package handler

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/multica-ai/multica/server/internal/auth"
	"github.com/multica-ai/multica/server/internal/middleware"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// Per-user runtime host provisioning — plan A, milestone M1 (docker driver).
//
// Lifecycle: SSO login (or the 60s reconciler) creates ONE container host per
// user for their primary workspace. The container receives a one-time
// bootstrap secret (SHA-256 hash at rest, 5-minute TTL) and exchanges it at
// POST /api/runtime-hosts/bootstrap for:
//   - an owner-bound PAT (the daemon registers runtimes as the user, private),
//   - a credential-gateway virtual key (LLM traffic authenticates to the
//     co-located gateway, which fetches short-lived vendor tokens from the
//     internal feed below — the refresh token NEVER leaves this server).
//
// The secret is consumed by a CAS inside the exchange transaction: a replay
// (or a second concurrent exchange) matches zero rows and gets 403. Recovery
// is always "recreate with fresh credentials": the reconciler inspects active
// hosts and re-provisions confirmed-dead ones, revoking the previous PAT.
//
// Credential egress points (all server-side, all audit-logged by fingerprint
// only): the bootstrap exchange (PAT + virtual key), the internal gateway
// feed (short-lived vendor access token, shared-secret authenticated), and
// the daemon feed (same short-lived token, owner-bound via DaemonAuth).

const (
	runtimeHostStatusProvisioning = "provisioning"
	runtimeHostStatusActive       = "active"
	runtimeHostStatusFailed       = "failed"
	// runtimeHostStatusRecycled is reserved for idle-TTL / offboarding teardown
	// (later milestone); the reconciler treats it as re-provisionable.
	runtimeHostStatusRecycled = "recycled"

	runtimeHostBootstrapTTL   = 5 * time.Minute
	runtimeHostRetryBackoff   = 5 * time.Minute
	runtimeHostReconcileTick  = 60 * time.Second
	runtimeHostReconcileBatch = 50
	runtimeHostPATValidity    = 90 * 24 * time.Hour
	runtimeHostPATName        = "runtime-host"

	runtimeHostDefaultNetwork = "multica-runtime-net"
	// The vendor CLI exposes its models under the built-in "codefree" provider
	// id; a custom provider id is not registered by the CLI's config loader.
	runtimeHostDefaultModel = "codefree/Qwen3.8-27B-TokenPlan"
	// HTTPS port of the co-located gateway's signed vendor facade.
	runtimeHostFacadePort = "8443"
)

// RuntimeHostContainerSpec is the driver-neutral description of one host.
type RuntimeHostContainerSpec struct {
	Name       string
	Image      string
	Env        []string
	Labels     map[string]string
	Network    string
	ExtraHosts []string // "host:ip" entries appended to /etc/hosts
}

// RuntimeHostDriver abstracts the container engine so tests (and later the
// CCSE pod driver) can substitute the docker implementation.
type RuntimeHostDriver interface {
	// EnsureContainer (re)creates the container from scratch and starts it.
	EnsureContainer(ctx context.Context, spec RuntimeHostContainerSpec) error
	// ContainerRunning reports false with nil error when the container is
	// absent; a non-nil error means "unknown" and must NOT trigger teardown.
	ContainerRunning(ctx context.Context, name string) (bool, error)
	RemoveContainer(ctx context.Context, name string) error
}

// DockerDriver talks to the Engine API over the mounted unix socket using
// only the standard library (no docker SDK dependency).
type DockerDriver struct {
	client *http.Client
}

func NewDockerDriver(socketPath string) *DockerDriver {
	if strings.TrimSpace(socketPath) == "" {
		socketPath = "/var/run/docker.sock"
	}
	return &DockerDriver{client: &http.Client{
		Timeout: 60 * time.Second,
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				var d net.Dialer
				return d.DialContext(ctx, "unix", socketPath)
			},
		},
	}}
}

func (d *DockerDriver) do(ctx context.Context, method, path string, body any) (int, []byte, error) {
	var rdr io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return 0, nil, err
		}
		rdr = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, "http://docker"+path, rdr)
	if err != nil {
		return 0, nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := d.client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return resp.StatusCode, nil, err
	}
	return resp.StatusCode, data, nil
}

// dockerErrorMessage extracts the engine's human-readable error, truncated.
// Response bodies never contain our request env (secrets), so this is safe.
func dockerErrorMessage(body []byte) string {
	var e struct {
		Message string `json:"message"`
	}
	if json.Unmarshal(body, &e) == nil && e.Message != "" {
		if len(e.Message) > 200 {
			return e.Message[:200]
		}
		return e.Message
	}
	return ""
}

func (d *DockerDriver) removeByName(ctx context.Context, name string) error {
	status, body, err := d.do(ctx, http.MethodDelete, "/v1.43/containers/"+url.PathEscape(name)+"?force=true&v=true", nil)
	if err != nil {
		return err
	}
	if status == http.StatusNotFound || status == http.StatusNoContent {
		return nil
	}
	return fmt.Errorf("docker remove %s: %d %s", name, status, dockerErrorMessage(body))
}

func (d *DockerDriver) EnsureContainer(ctx context.Context, spec RuntimeHostContainerSpec) error {
	// Recreate from scratch: a stale container may hold a consumed bootstrap
	// secret or a revoked PAT; recovery always means fresh credentials.
	if err := d.removeByName(ctx, spec.Name); err != nil {
		return err
	}
	body := map[string]any{
		"Image":  spec.Image,
		"Env":    spec.Env,
		"Labels": spec.Labels,
		"HostConfig": map[string]any{
			"NetworkMode": spec.Network,
			"ExtraHosts":  spec.ExtraHosts,
		},
	}
	createPath := "/v1.43/containers/create?name=" + url.QueryEscape(spec.Name)
	var created struct {
		Id string `json:"Id"`
	}
	status, respBody, err := d.do(ctx, http.MethodPost, createPath, body)
	if err != nil {
		return err
	}
	if status == http.StatusConflict {
		// Name raced with another provisioner; remove and retry once.
		if err := d.removeByName(ctx, spec.Name); err != nil {
			return err
		}
		status, respBody, err = d.do(ctx, http.MethodPost, createPath, body)
		if err != nil {
			return err
		}
	}
	if status != http.StatusCreated {
		return fmt.Errorf("docker create %s: %d %s", spec.Name, status, dockerErrorMessage(respBody))
	}
	if err := json.Unmarshal(respBody, &created); err != nil || created.Id == "" {
		return fmt.Errorf("docker create %s: malformed response", spec.Name)
	}
	status, respBody, err = d.do(ctx, http.MethodPost, "/v1.43/containers/"+created.Id+"/start", nil)
	if err != nil {
		return err
	}
	if status != http.StatusNoContent && status != http.StatusNotModified {
		return fmt.Errorf("docker start %s: %d %s", spec.Name, status, dockerErrorMessage(respBody))
	}
	return nil
}

func (d *DockerDriver) ContainerRunning(ctx context.Context, name string) (bool, error) {
	status, body, err := d.do(ctx, http.MethodGet, "/v1.43/containers/"+url.PathEscape(name)+"/json", nil)
	if err != nil {
		return false, err
	}
	if status == http.StatusNotFound {
		return false, nil
	}
	if status != http.StatusOK {
		return false, fmt.Errorf("docker inspect %s: %d %s", name, status, dockerErrorMessage(body))
	}
	var insp struct {
		State struct {
			Running bool `json:"Running"`
		} `json:"State"`
	}
	if err := json.Unmarshal(body, &insp); err != nil {
		return false, err
	}
	return insp.State.Running, nil
}

func (d *DockerDriver) RemoveContainer(ctx context.Context, name string) error {
	return d.removeByName(ctx, name)
}

// RuntimeHostProvisioner owns the docker-side lifecycle. nil on the Handler
// means the feature is off and every call site stays inert.
type RuntimeHostProvisioner struct {
	DB                dbExecutor
	Queries           *db.Queries
	PATCache          *auth.PATCache
	Driver            RuntimeHostDriver
	Image             string
	Network           string
	ServerURL         string // host → server base URL (container network)
	GatewayURL        string // host → credential gateway base URL; empty = no LLM gateway
	GatewayAdminToken string
	FacadeURL         string // host → signed vendor facade (HTTPS); empty = derive from GatewayURL
	Model             string
	ExtraHosts        []string
	HTTPClient        *http.Client
}

// NewRuntimeHostProvisionerFromEnv builds the provisioner when the deployment
// opts in (MULTICA_RUNTIME_HOST_DRIVER=docker + image + server URL). Any
// missing prerequisite disables the feature with one log line; SSO login is
// never affected.
func NewRuntimeHostProvisionerFromEnv(h *Handler) *RuntimeHostProvisioner {
	driver := strings.ToLower(strings.TrimSpace(os.Getenv("MULTICA_RUNTIME_HOST_DRIVER")))
	if driver == "" {
		return nil
	}
	if driver != "docker" {
		slog.Warn("runtime host provisioning disabled: unknown driver", "driver", driver)
		return nil
	}
	image := strings.TrimSpace(os.Getenv("MULTICA_RUNTIME_HOST_IMAGE"))
	serverURL := strings.TrimRight(strings.TrimSpace(os.Getenv("MULTICA_RUNTIME_HOST_SERVER_URL")), "/")
	if image == "" || serverURL == "" || h.DB == nil || h.Queries == nil {
		slog.Warn("runtime host provisioning disabled: prerequisites missing",
			"image_configured", image != "", "server_url_configured", serverURL != "")
		return nil
	}
	gatewayURL := strings.TrimRight(strings.TrimSpace(os.Getenv("MULTICA_CREDENTIAL_GATEWAY_URL")), "/")
	gatewayAdmin := os.Getenv("MULTICA_CREDENTIAL_GATEWAY_ADMIN_TOKEN")
	if gatewayURL != "" && gatewayAdmin == "" {
		slog.Warn("runtime host provisioning disabled: gateway url set without admin token")
		return nil
	}
	network := strings.TrimSpace(os.Getenv("MULTICA_RUNTIME_HOST_NETWORK"))
	if network == "" {
		network = runtimeHostDefaultNetwork
	}
	facadeURL := strings.TrimRight(strings.TrimSpace(os.Getenv("MULTICA_RUNTIME_HOST_FACADE_URL")), "/")
	if facadeURL == "" && gatewayURL != "" {
		facadeURL = runtimeHostFacadeURL(gatewayURL)
	}
	model := strings.TrimSpace(os.Getenv("MULTICA_RUNTIME_HOST_MODEL"))
	if model == "" {
		model = runtimeHostDefaultModel
	}
	var extraHosts []string
	for _, entry := range strings.Split(os.Getenv("MULTICA_RUNTIME_HOST_EXTRA_HOSTS"), ",") {
		if entry = strings.TrimSpace(entry); entry != "" {
			extraHosts = append(extraHosts, entry)
		}
	}
	slog.Info("runtime host provisioning enabled",
		"driver", driver, "image", image, "network", network, "gateway_configured", gatewayURL != "")
	return &RuntimeHostProvisioner{
		DB:                h.DB,
		Queries:           h.Queries,
		PATCache:          h.PATCache,
		Driver:            NewDockerDriver(os.Getenv("MULTICA_RUNTIME_HOST_SOCKET")),
		Image:             image,
		Network:           network,
		ServerURL:         serverURL,
		GatewayURL:        gatewayURL,
		GatewayAdminToken: gatewayAdmin,
		FacadeURL:         facadeURL,
		Model:             model,
		ExtraHosts:        extraHosts,
		HTTPClient:        &http.Client{Timeout: 15 * time.Second},
	}
}

// EnsureHostsForUser provisions (or health-checks) the user's primary
// workspace host. Called asynchronously after SSO login and by the reconciler.
// Users without a workspace yet (fresh signup, onboarding pending) are picked
// up by a later reconciler tick.
func (p *RuntimeHostProvisioner) EnsureHostsForUser(ctx context.Context, userID pgtype.UUID) error {
	workspaces, err := p.Queries.ListWorkspaces(ctx, userID)
	if err != nil {
		return fmt.Errorf("list workspaces: %w", err)
	}
	if len(workspaces) == 0 {
		return nil
	}
	return p.ensureHost(ctx, userID, workspaces[0].ID, false)
}

type runtimeHostRow struct {
	ID                 pgtype.UUID
	HostRef            pgtype.Text
	Status             string
	BootstrapExpiresAt pgtype.Timestamptz
	NextAttemptAt      pgtype.Timestamptz
	PatID              pgtype.UUID
}

func (p *RuntimeHostProvisioner) readHostRow(ctx context.Context, userID, workspaceID pgtype.UUID) (*runtimeHostRow, error) {
	var row runtimeHostRow
	err := p.DB.QueryRow(ctx, `
		SELECT id, host_ref, status, bootstrap_expires_at, next_attempt_at, pat_id
		FROM runtime_host WHERE user_id = $1 AND workspace_id = $2`,
		userID, workspaceID).Scan(&row.ID, &row.HostRef, &row.Status, &row.BootstrapExpiresAt, &row.NextAttemptAt, &row.PatID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &row, nil
}

func (p *RuntimeHostProvisioner) ensureHost(ctx context.Context, userID, workspaceID pgtype.UUID, force bool) error {
	row, err := p.readHostRow(ctx, userID, workspaceID)
	if err != nil {
		return err
	}
	confirmedDead := false
	if row != nil && !force {
		switch row.Status {
		case runtimeHostStatusActive:
			running, err := p.Driver.ContainerRunning(ctx, row.HostRef.String)
			if err != nil {
				// Unknown state (engine hiccup): never tear down on a guess.
				return fmt.Errorf("inspect host container: %w", err)
			}
			if running {
				return nil
			}
			// Confirmed stopped: fall through and re-provision immediately,
			// bypassing the recent-activation guard below.
			confirmedDead = true
		case runtimeHostStatusProvisioning:
			if row.BootstrapExpiresAt.Valid && row.BootstrapExpiresAt.Time.After(time.Now()) {
				return nil // an exchange window is still open
			}
		case runtimeHostStatusFailed:
			if row.NextAttemptAt.Valid && row.NextAttemptAt.Time.After(time.Now()) {
				return nil // backing off
			}
		}
	}

	secret, err := generateRuntimeHostSecret()
	if err != nil {
		return err
	}
	name := runtimeHostName(userID, workspaceID)

	// CAS upsert: win the provisioning race or skip. A concurrent provisioner
	// that already opened a fresh exchange window keeps ownership; a host
	// activated in the last 30s is left alone UNLESS this pass inspected it
	// and confirmed it dead. force (user-initiated rebuild) overrides all.
	var hostID pgtype.UUID
	err = p.DB.QueryRow(ctx, `
		INSERT INTO runtime_host (user_id, workspace_id, driver, host_ref, status, bootstrap_secret_hash, bootstrap_expires_at)
		VALUES ($1, $2, 'docker', $3, 'provisioning', $4, now() + ($5::int * interval '1 second'))
		ON CONFLICT (user_id, workspace_id) DO UPDATE SET
			host_ref = EXCLUDED.host_ref,
			status = 'provisioning',
			bootstrap_secret_hash = EXCLUDED.bootstrap_secret_hash,
			bootstrap_expires_at = EXCLUDED.bootstrap_expires_at,
			pat_id = NULL,
			next_attempt_at = NULL,
			updated_at = now()
		WHERE $6::boolean
		   OR $7::boolean
		   OR (runtime_host.status <> 'provisioning'
		       AND (runtime_host.status <> 'active' OR runtime_host.updated_at <= now() - interval '30 seconds'))
		   OR (runtime_host.status = 'provisioning'
		       AND (runtime_host.bootstrap_expires_at IS NULL OR runtime_host.bootstrap_expires_at <= now()))
		RETURNING id`,
		userID, workspaceID, name, hashRuntimeHostSecret(secret),
		int(runtimeHostBootstrapTTL/time.Second), force, confirmedDead).Scan(&hostID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil // another provisioner owns this host right now
	}
	if err != nil {
		return err
	}

	// Revoke the previous host PAT so a recreated host never leaves two live
	// credentials behind. Best effort: the old container is removed below.
	if row != nil && row.PatID.Valid {
		if hash, err := p.Queries.RevokePersonalAccessToken(ctx, db.RevokePersonalAccessTokenParams{
			ID:     row.PatID,
			UserID: userID,
		}); err != nil {
			slog.Warn("runtime host old PAT revoke failed", "user_id", uuidToString(userID), "error", err)
		} else if p.PATCache != nil {
			p.PATCache.Invalidate(ctx, hash)
		}
	}

	spec := RuntimeHostContainerSpec{
		Name:       name,
		Image:      p.Image,
		Network:    p.Network,
		ExtraHosts: p.ExtraHosts,
		Labels: map[string]string{
			"multica.runtime-host": "true",
			"multica.user-id":      uuidToString(userID),
			"multica.workspace-id": uuidToString(workspaceID),
		},
		Env: []string{
			"MULTICA_BOOTSTRAP_SECRET=" + secret,
			"MULTICA_SERVER_URL=" + p.ServerURL,
			"MULTICA_WORKSPACE_ID=" + uuidToString(workspaceID),
			"MULTICA_DAEMON_AUTO_UPDATE=false",
			"MULTICA_DAEMON_AUTO_RELOAD=false",
		},
	}
	if err := p.Driver.EnsureContainer(ctx, spec); err != nil {
		p.markHostFailed(ctx, hostID)
		return fmt.Errorf("ensure host container: %w", err)
	}
	slog.Info("runtime host container started",
		"user_id", uuidToString(userID), "workspace_id", uuidToString(workspaceID), "host", name)
	return nil
}

func (p *RuntimeHostProvisioner) markHostFailed(ctx context.Context, hostID pgtype.UUID) {
	if _, err := p.DB.Exec(ctx, `
		UPDATE runtime_host SET status = 'failed',
			next_attempt_at = now() + ($2::int * interval '1 second'), updated_at = now()
		WHERE id = $1`, hostID, int(runtimeHostRetryBackoff/time.Second)); err != nil {
		slog.Warn("runtime host failed-mark failed", "host_id", uuidToString(hostID), "error", err)
	}
}

// RunReconciler is the background loop started from main.go: it provisions
// hosts for active bindings that missed the login hook (server restart,
// onboarding after signup) and recovers confirmed-dead containers.
func (p *RuntimeHostProvisioner) RunReconciler(ctx context.Context) {
	slog.Info("runtime host reconciler started", "interval", runtimeHostReconcileTick.String())
	p.reconcileOnce(ctx)
	ticker := time.NewTicker(runtimeHostReconcileTick)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			p.reconcileOnce(ctx)
		}
	}
}

func (p *RuntimeHostProvisioner) reconcileOnce(ctx context.Context) {
	rows, err := p.DB.Query(ctx, `
		SELECT user_id FROM rdcloud_identity WHERE status = 'active'
		ORDER BY updated_at ASC LIMIT $1`, runtimeHostReconcileBatch)
	if err != nil {
		if ctx.Err() == nil {
			slog.Warn("runtime host reconcile scan failed", "error", err)
		}
		return
	}
	var ids []pgtype.UUID
	for rows.Next() {
		var id pgtype.UUID
		if err := rows.Scan(&id); err == nil {
			ids = append(ids, id)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		slog.Warn("runtime host reconcile scan failed", "error", err)
		return
	}
	for _, id := range ids {
		if ctx.Err() != nil {
			return
		}
		if err := p.EnsureHostsForUser(ctx, id); err != nil {
			slog.Warn("runtime host reconcile failed", "user_id", uuidToString(id), "error", err)
		}
	}
}

// registerGatewayKey upserts the user's virtual key on the credential gateway
// (idempotent per user; a rebuild rotates the key). Runs inside the bootstrap
// transaction: a gateway failure rolls the whole exchange back, leaving the
// secret unconsumed for a retry.
func (p *RuntimeHostProvisioner) registerGatewayKey(ctx context.Context, userID pgtype.UUID, virtualKey, vendorHost string) error {
	body, err := json.Marshal(map[string]string{
		"virtual_key": virtualKey,
		"user_id":     uuidToString(userID),
		"vendor_host": vendorHost,
	})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.GatewayURL+"/admin/users", bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Admin-Token", p.GatewayAdminToken)
	resp, err := p.HTTPClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusNoContent {
		return fmt.Errorf("gateway admin returned %d: %s", resp.StatusCode, dockerErrorMessage(respBody))
	}
	return nil
}

func runtimeHostName(userID, workspaceID pgtype.UUID) string {
	u := uuidToString(userID)
	w := uuidToString(workspaceID)
	return "multica-host-" + u[:8] + "-" + w[:8]
}

func generateRuntimeHostSecret() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

func hashRuntimeHostSecret(secret string) string {
	sum := sha256.Sum256([]byte(secret))
	return hex.EncodeToString(sum[:])
}

func generateVirtualKey() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return "vk-" + hex.EncodeToString(b), nil
}

// ---------------------------------------------------------------------------
// Bootstrap exchange (public route; the one-time secret IS the credential).
// ---------------------------------------------------------------------------

type runtimeHostBootstrapRequest struct {
	Secret string `json:"secret"`
}

type runtimeHostGatewayConfig struct {
	BaseURL    string `json:"base_url"`
	VirtualKey string `json:"virtual_key"`
	Model      string `json:"model"`
	// FacadeURL is the HTTPS endpoint the vendor CLI talks to. The sandbox
	// presents its virtual key as a placeholder access token; the facade
	// resolves it to the user and signs the upstream request. No real vendor
	// credential ever enters the host.
	FacadeURL string `json:"facade_url,omitempty"`
	// RdcloudUserID is the enterprise user id the CLI requires in its
	// environment. It is an identifier, not a credential.
	RdcloudUserID string `json:"rdcloud_user_id,omitempty"`
	// VendorBaseURL is the origin the CLI must believe it talks to. The vendor
	// MCP trust predicate compares origins, so pointing the CLI at the facade
	// hostname makes it drop every vendor MCP target. Keeping the vendor origin
	// and pinning its hostname to the gateway inside the host's own network
	// namespace passes the check with zero payload rewriting.
	VendorBaseURL string `json:"vendor_base_url,omitempty"`
	VendorHost    string `json:"vendor_host,omitempty"`
	GatewayIP     string `json:"gateway_ip,omitempty"`
}

// runtimeHostFacadeURL derives the facade base from the gateway URL: same
// host, HTTPS, facade port. The host fetches the facade's CA certificate from
// the gateway's plain HTTP port at bootstrap.
func runtimeHostFacadeURL(gatewayURL string) string {
	u, err := url.Parse(gatewayURL)
	if err != nil || u.Hostname() == "" {
		return ""
	}
	return "https://" + net.JoinHostPort(u.Hostname(), runtimeHostFacadePort)
}

type runtimeHostBootstrapResponse struct {
	Token        string                    `json:"token"`
	PATExpiresAt string                    `json:"pat_expires_at"`
	WorkspaceID  string                    `json:"workspace_id"`
	Gateway      *runtimeHostGatewayConfig `json:"gateway,omitempty"`
}

// BootstrapRuntimeHost exchanges a one-time secret for the host credentials.
// The vendor refresh token is NEVER part of the response: the host talks to
// the credential gateway with its virtual key, and only the gateway may pull
// short-lived vendor access tokens from the internal feed.
func (h *Handler) BootstrapRuntimeHost(w http.ResponseWriter, r *http.Request) {
	if h.RuntimeHosts == nil || h.TxStarter == nil || h.Queries == nil || h.DB == nil {
		writeError(w, http.StatusNotFound, "runtime host provisioning is not enabled")
		return
	}
	var req runtimeHostBootstrapRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 4<<10)).Decode(&req); err != nil || strings.TrimSpace(req.Secret) == "" {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	secretHash := hashRuntimeHostSecret(req.Secret)
	ctx := r.Context()

	var hostID, userID, workspaceID pgtype.UUID
	err := h.DB.QueryRow(ctx, `
		SELECT id, user_id, workspace_id FROM runtime_host
		WHERE bootstrap_secret_hash = $1 AND status = 'provisioning' AND bootstrap_expires_at > now()`,
		secretHash).Scan(&hostID, &userID, &workspaceID)
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusForbidden, "bootstrap secret invalid, expired or already consumed")
		return
	}
	if err != nil {
		slog.Warn("runtime host bootstrap lookup failed", "error", err)
		writeError(w, http.StatusInternalServerError, "bootstrap lookup failed")
		return
	}

	// A dead lineage gets no credentials: the host would register but every
	// task would fail at the gateway. Ask for a fresh srdcloud sign-in first.
	var identityStatus, rdcloudUserID string
	err = h.DB.QueryRow(ctx, `SELECT status, rdcloud_user_id FROM rdcloud_identity WHERE user_id = $1`, userID).Scan(&identityStatus, &rdcloudUserID)
	if err != nil || identityStatus != rdcloudIdentityActive {
		writeError(w, http.StatusConflict, "rdcloud binding is not active; sign in with srdcloud again")
		return
	}

	tx, err := h.TxStarter.Begin(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to start transaction")
		return
	}
	defer tx.Rollback(context.WithoutCancel(ctx))
	qtx := h.Queries.WithTx(tx)

	// Re-check under the row lock: a concurrent exchange may have consumed it.
	var lockedStatus string
	err = tx.QueryRow(ctx, `
		SELECT status FROM runtime_host
		WHERE id = $1 AND bootstrap_secret_hash = $2 AND bootstrap_expires_at > now()
		FOR UPDATE`, hostID, secretHash).Scan(&lockedStatus)
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusForbidden, "bootstrap secret invalid, expired or already consumed")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "bootstrap lock failed")
		return
	}
	if lockedStatus != runtimeHostStatusProvisioning {
		writeError(w, http.StatusForbidden, "bootstrap secret invalid, expired or already consumed")
		return
	}

	rawPAT, err := auth.GeneratePATToken()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to generate token")
		return
	}
	expiresAt := pgtype.Timestamptz{Time: time.Now().Add(runtimeHostPATValidity), Valid: true}
	pat, err := qtx.CreatePersonalAccessToken(ctx, db.CreatePersonalAccessTokenParams{
		UserID:      userID,
		Name:        runtimeHostPATName,
		TokenHash:   auth.HashToken(rawPAT),
		TokenPrefix: rawPAT[:12],
		ExpiresAt:   expiresAt,
	})
	if err != nil {
		slog.Warn("runtime host PAT mint failed", "user_id", uuidToString(userID), "error", err)
		writeError(w, http.StatusInternalServerError, "failed to create host credential")
		return
	}

	resp := runtimeHostBootstrapResponse{
		Token:        rawPAT,
		PATExpiresAt: expiresAt.Time.UTC().Format(time.RFC3339),
		WorkspaceID:  uuidToString(workspaceID),
	}
	if p := h.RuntimeHosts; p.GatewayURL != "" {
		vk, err := generateVirtualKey()
		if err != nil {
			writeError(w, http.StatusInternalServerError, "failed to generate gateway key")
			return
		}
		vendorBase := rdcloudProviderBaseURL()
		vendorHost := ""
		if u, perr := url.Parse(vendorBase); perr == nil {
			vendorHost = u.Hostname()
		}
		if err := p.registerGatewayKey(ctx, userID, vk, vendorHost); err != nil {
			slog.Warn("runtime host gateway registration failed", "user_id", uuidToString(userID), "error", err)
			writeError(w, http.StatusBadGateway, "credential gateway registration failed")
			return
		}
		// Resolve the gateway on the shared container network so the host can
		// pin the vendor hostname to it. Best effort: an empty value only
		// disables the transparent MCP path, never task execution.
		gatewayIP := ""
		if u, perr := url.Parse(p.GatewayURL); perr == nil && u.Hostname() != "" {
			lookupCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			if ips, lerr := net.DefaultResolver.LookupHost(lookupCtx, u.Hostname()); lerr == nil && len(ips) > 0 {
				gatewayIP = ips[0]
			}
			cancel()
		}
		resp.Gateway = &runtimeHostGatewayConfig{
			BaseURL:       p.GatewayURL + "/v1",
			VirtualKey:    vk,
			Model:         p.Model,
			FacadeURL:     p.FacadeURL,
			RdcloudUserID: rdcloudUserID,
			VendorBaseURL: vendorBase,
			VendorHost:    vendorHost,
			GatewayIP:     gatewayIP,
		}
	}

	// Consume the secret exactly once. Zero rows means a concurrent exchange
	// won the race; roll back (the PAT mint above dies with the transaction).
	tag, err := tx.Exec(ctx, `
		UPDATE runtime_host SET
			status = 'active', bootstrap_secret_hash = NULL, bootstrap_expires_at = NULL,
			pat_id = $2, updated_at = now()
		WHERE id = $1 AND status = 'provisioning' AND bootstrap_secret_hash = $3`,
		hostID, pat.ID, secretHash)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "bootstrap consume failed")
		return
	}
	if tag.RowsAffected() == 0 {
		writeError(w, http.StatusForbidden, "bootstrap secret invalid, expired or already consumed")
		return
	}
	if err := tx.Commit(ctx); err != nil {
		writeError(w, http.StatusInternalServerError, "bootstrap commit failed")
		return
	}
	slog.Info("runtime host bootstrapped",
		"user_id", uuidToString(userID), "workspace_id", uuidToString(workspaceID), "pat_id", uuidToString(pat.ID))
	writeJSON(w, http.StatusOK, resp)
}

// ---------------------------------------------------------------------------
// Internal credential feed (credential gateway only; shared-secret auth).
// ---------------------------------------------------------------------------

// GetInternalRdcloudCredential serves the co-located credential gateway a
// short-lived vendor access token for one user. The refresh token never
// appears here. 404 when the deployment has not configured the shared secret
// (feature off), 403 on a wrong secret, 409 when the binding cannot serve.
// Audit logs carry a token fingerprint only — never the token value.
func (h *Handler) GetInternalRdcloudCredential(w http.ResponseWriter, r *http.Request) {
	shared := os.Getenv("MULTICA_GATEWAY_SHARED_SECRET")
	if shared == "" {
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	provided := r.Header.Get("X-Internal-Secret")
	if subtle.ConstantTimeCompare([]byte(provided), []byte(shared)) != 1 {
		writeError(w, http.StatusForbidden, "invalid internal secret")
		return
	}
	userID, ok := parseUUIDOrBadRequest(w, r.URL.Query().Get("user_id"), "user_id")
	if !ok {
		return
	}
	cred, err := h.rdcloudFreshAccessToken(r.Context(), userID)
	if err != nil {
		switch {
		case errors.Is(err, pgx.ErrNoRows), errors.Is(err, errRdcloudNotUsable):
			writeError(w, http.StatusConflict, "rdcloud binding is not active for this user")
		default:
			slog.Warn("internal rdcloud credential failed", "user_id", uuidToString(userID), "error", err)
			writeError(w, http.StatusInternalServerError, "failed to load rdcloud credential")
		}
		return
	}
	providerBase := rdcloudProviderBaseURL()
	if providerBase == "" {
		writeError(w, http.StatusServiceUnavailable, "rdcloud provider base url not configured")
		return
	}
	expiresAt := ""
	if cred.ExpiresAt.Valid {
		expiresAt = cred.ExpiresAt.Time.UTC().Format(time.RFC3339)
	}
	sum := sha256.Sum256([]byte(cred.AccessToken))
	slog.Info("internal rdcloud credential issued",
		"user_id", uuidToString(userID), "token_fp", hex.EncodeToString(sum[:])[:10])
	writeJSON(w, http.StatusOK, map[string]string{
		"access_token":      cred.AccessToken,
		"expires_at":        expiresAt,
		"rdcloud_user_id":   cred.RdcloudUserID,
		"client_id":         os.Getenv("RDCLOUD_CLIENT_ID"),
		"provider_base_url": providerBase,
	})
}

// GetDaemonRdcloudCredential serves the owner's runtime host a short-lived
// vendor access token at task launch (task-level credential pull). Reached
// through DaemonAuth: a PAT/JWT caller is bound to its own user id, an mdt_
// caller to the token's owner — a sandbox can only ever receive its own
// credential. The refresh token never leaves this server; the sandbox holds
// the access token only in the child process environment, never on disk.
// Audit logs carry a token fingerprint only — never the token value.
func (h *Handler) GetDaemonRdcloudCredential(w http.ResponseWriter, r *http.Request) {
	userIDStr := requestUserID(r)
	if userIDStr == "" {
		userIDStr = middleware.DaemonTokenOwnerIDFromContext(r.Context())
	}
	if userIDStr == "" {
		writeError(w, http.StatusUnauthorized, "user not authenticated")
		return
	}
	userID, ok := parseUUIDOrBadRequest(w, userIDStr, "user_id")
	if !ok {
		return
	}
	cred, err := h.rdcloudFreshAccessToken(r.Context(), userID)
	if err != nil {
		switch {
		case errors.Is(err, pgx.ErrNoRows), errors.Is(err, errRdcloudNotUsable):
			writeError(w, http.StatusConflict, "rdcloud binding is not active for this user")
		default:
			slog.Warn("daemon rdcloud credential failed", "user_id", uuidToString(userID), "error", err)
			writeError(w, http.StatusInternalServerError, "failed to load rdcloud credential")
		}
		return
	}
	providerBase := rdcloudProviderBaseURL()
	if providerBase == "" {
		writeError(w, http.StatusServiceUnavailable, "rdcloud provider base url not configured")
		return
	}
	expiresAt := ""
	if cred.ExpiresAt.Valid {
		expiresAt = cred.ExpiresAt.Time.UTC().Format(time.RFC3339)
	}
	sum := sha256.Sum256([]byte(cred.AccessToken))
	slog.Info("daemon rdcloud credential issued",
		"user_id", uuidToString(userID), "token_fp", hex.EncodeToString(sum[:])[:10])
	writeJSON(w, http.StatusOK, map[string]string{
		"access_token":      cred.AccessToken,
		"expires_at":        expiresAt,
		"rdcloud_user_id":   cred.RdcloudUserID,
		"provider_base_url": providerBase,
	})
}

// ---------------------------------------------------------------------------
// User-facing host status / rebuild.
// ---------------------------------------------------------------------------

// GetMyRuntimeHost reports the caller's host provisioning state. Read-only;
// container_running is a best-effort engine inspect, never a mutation.
func (h *Handler) GetMyRuntimeHost(w http.ResponseWriter, r *http.Request) {
	userID, ok := requireUserID(w, r)
	if !ok {
		return
	}
	if h.RuntimeHosts == nil || h.DB == nil {
		writeJSON(w, http.StatusOK, map[string]any{"enabled": false})
		return
	}
	resp := map[string]any{"enabled": true, "provisioned": false}
	var status, hostRef, workspaceID string
	var updatedAt time.Time
	err := h.DB.QueryRow(r.Context(), `
		SELECT status, host_ref, workspace_id, updated_at FROM runtime_host
		WHERE user_id = $1 ORDER BY created_at ASC LIMIT 1`,
		parseUUID(userID)).Scan(&status, &hostRef, &workspaceID, &updatedAt)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		// Not provisioned yet: leave resp as-is.
	case err != nil:
		writeError(w, http.StatusInternalServerError, "failed to load runtime host")
		return
	default:
		resp["provisioned"] = true
		resp["status"] = status
		resp["host_ref"] = hostRef
		resp["workspace_id"] = workspaceID
		resp["updated_at"] = updatedAt.UTC().Format(time.RFC3339)
		if status == runtimeHostStatusActive {
			inspectCtx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
			running, err := h.RuntimeHosts.Driver.ContainerRunning(inspectCtx, hostRef)
			cancel()
			if err == nil {
				resp["container_running"] = running
			}
		}
	}
	writeJSON(w, http.StatusOK, resp)
}

// RebuildMyRuntimeHost force-recreates the caller's host with fresh
// credentials (revokes the old PAT, removes the container, re-provisions).
// Async: the response is 202 and the reconciler/hook completes the work.
func (h *Handler) RebuildMyRuntimeHost(w http.ResponseWriter, r *http.Request) {
	userID, ok := requireUserID(w, r)
	if !ok {
		return
	}
	if h.RuntimeHosts == nil || h.Queries == nil {
		writeError(w, http.StatusNotFound, "runtime host provisioning is not enabled")
		return
	}
	uid := parseUUID(userID)
	workspaces, err := h.Queries.ListWorkspaces(r.Context(), uid)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to load workspaces")
		return
	}
	if len(workspaces) == 0 {
		writeError(w, http.StatusConflict, "no workspace to host a runtime in")
		return
	}
	wsID := workspaces[0].ID
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
		defer cancel()
		if err := h.RuntimeHosts.ensureHost(ctx, uid, wsID, true); err != nil {
			slog.Warn("runtime host rebuild failed", "user_id", userID, "error", err)
		}
	}()
	writeJSON(w, http.StatusAccepted, map[string]string{"status": "rebuilding"})
}