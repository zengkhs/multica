package handler

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

// Scheme A: OpenAI-compatible model API for external tools.
//
// The credential gateway owns the real vendor credential and exposes
// GET /v1/models + POST /v1/chat/completions over a short-lived virtual key.
// External users get their own "external" virtual key, distinct from the
// "runtime" key used by their runtime host daemon: rotating or revoking one
// never disturbs the other. The server only stores the external key so the
// owning user can view/copy it from Settings; the gateway stores its hash.

const (
	externalModelAPIKeyPrefix = "mul_ext_"
	externalModelAPIKeyBytes  = 32
	externalModelAPIPort      = "18001"
)

type externalModelAPIResponse struct {
	Enabled            bool     `json:"enabled"`
	BaseURL            string   `json:"base_url"`
	Models             []string `json:"models"`
	HasKey             bool     `json:"has_key"`
	KeyMask            string   `json:"key_mask,omitempty"`
	VirtualKey         string   `json:"virtual_key,omitempty"`
	CreatedAt          string   `json:"created_at,omitempty"`
	RateLimitPerMinute int      `json:"rate_limit_per_minute"`
}

func (h *Handler) externalModelAPIBaseURL() string {
	if override := strings.TrimSpace(os.Getenv("MULTICA_EXTERNAL_MODEL_API_BASE_URL")); override != "" {
		return strings.TrimRight(override, "/")
	}
	if h.RuntimeHosts == nil || h.RuntimeHosts.GatewayURL == "" {
		return ""
	}
	u, err := url.Parse(h.RuntimeHosts.GatewayURL)
	if err != nil || u.Hostname() == "" {
		return ""
	}
	u.Host = u.Hostname() + ":" + externalModelAPIPort
	u.Path = "/v1"
	u.RawQuery = ""
	return strings.TrimRight(u.String(), "/")
}

type externalModelAPIKeyRow struct {
	virtualKey string
	vkFP       string
	vkHash     string
	createdAt  time.Time
}

func (h *Handler) loadExternalModelAPIKey(ctx context.Context, userID pgtype.UUID) (externalModelAPIKeyRow, error) {
	var row externalModelAPIKeyRow
	err := h.DB.QueryRow(ctx, `
		SELECT virtual_key, vk_fp, vk_hash, created_at
		FROM rdcloud_external_model_api_key
		WHERE user_id = $1`, userID).
		Scan(&row.virtualKey, &row.vkFP, &row.vkHash, &row.createdAt)
	return row, err
}

func (h *Handler) externalModelAPIPayload(ctx context.Context, userID, userUUID string, revealKey string) (externalModelAPIResponse, error) {
	out := externalModelAPIResponse{
		Enabled:            true,
		BaseURL:            h.externalModelAPIBaseURL(),
		Models:             []string{},
		RateLimitPerMinute: 60,
	}
	cat, err := h.fetchGatewayCatalog(ctx, userUUID)
	if err != nil {
		slog.Warn("external model api: catalog unavailable", "user_id", userUUID, "error", err)
	} else if len(cat.Models) > 0 {
		out.Models = cat.Models
	}
	if h.DB != nil {
		row, err := h.loadExternalModelAPIKey(ctx, parseUUID(userID))
		if err == nil {
			out.HasKey = true
			out.KeyMask = maskAPIKey(row.virtualKey)
			out.CreatedAt = row.createdAt.UTC().Format(time.RFC3339)
			if revealKey != "" {
				out.VirtualKey = revealKey
			}
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return out, err
		}
	}
	return out, nil
}

// GetMyExternalModelAPI returns the external OpenAI-compatible endpoint, the
// available models, and the masked state of the caller's external virtual key.
func (h *Handler) GetMyExternalModelAPI(w http.ResponseWriter, r *http.Request) {
	userID, ok := requireUserID(w, r)
	if !ok {
		return
	}
	if h.RuntimeHosts == nil || h.RuntimeHosts.GatewayURL == "" || h.DB == nil {
		writeError(w, http.StatusNotFound, "external model API is not enabled")
		return
	}
	out, err := h.externalModelAPIPayload(r.Context(), userID, userID, "")
	if err != nil {
		slog.Warn("load external model api failed", "user_id", userID, "error", err)
		writeError(w, http.StatusInternalServerError, "failed to load external model API configuration")
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// RotateMyExternalModelAPI mints a fresh external virtual key, registers it on
// the gateway under (user_id, "external"), and returns the plaintext key once.
func (h *Handler) RotateMyExternalModelAPI(w http.ResponseWriter, r *http.Request) {
	userID, ok := requireUserID(w, r)
	if !ok {
		return
	}
	if h.RuntimeHosts == nil || h.RuntimeHosts.GatewayURL == "" || h.DB == nil {
		writeError(w, http.StatusNotFound, "external model API is not enabled")
		return
	}
	raw := make([]byte, externalModelAPIKeyBytes)
	if _, err := rand.Read(raw); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to generate virtual key")
		return
	}
	vk := externalModelAPIKeyPrefix + hex.EncodeToString(raw)
	sum := sha256.Sum256([]byte(vk))
	vkHash := hex.EncodeToString(sum[:])
	vkFP := fp(vk)
	uid := parseUUID(userID)
	if err := h.RuntimeHosts.registerGatewayKeyWithKind(r.Context(), uid, vk, "", "external"); err != nil {
		slog.Warn("external model api: gateway register failed", "user_id", userID, "error", err)
		writeError(w, http.StatusBadGateway, "failed to register external virtual key")
		return
	}
	if _, err := h.DB.Exec(r.Context(), `
		INSERT INTO rdcloud_external_model_api_key (user_id, virtual_key, vk_fp, vk_hash, created_at)
		VALUES ($1, $2, $3, $4, now())
		ON CONFLICT (user_id) DO UPDATE SET
			virtual_key = EXCLUDED.virtual_key,
			vk_fp = EXCLUDED.vk_fp,
			vk_hash = EXCLUDED.vk_hash,
			created_at = now()`, uid, vk, vkFP, vkHash); err != nil {
		slog.Warn("external model api: save key failed", "user_id", userID, "error", err)
		_ = h.RuntimeHosts.deregisterGatewayKeyWithKind(r.Context(), uid, "external")
		writeError(w, http.StatusInternalServerError, "failed to save external virtual key")
		return
	}
	out, err := h.externalModelAPIPayload(r.Context(), userID, userID, vk)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to load external model API configuration")
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// RevokeMyExternalModelAPI retires the caller's external virtual key only.
func (h *Handler) RevokeMyExternalModelAPI(w http.ResponseWriter, r *http.Request) {
	userID, ok := requireUserID(w, r)
	if !ok {
		return
	}
	if h.RuntimeHosts == nil || h.RuntimeHosts.GatewayURL == "" || h.DB == nil {
		writeError(w, http.StatusNotFound, "external model API is not enabled")
		return
	}
	uid := parseUUID(userID)
	if err := h.RuntimeHosts.deregisterGatewayKeyWithKind(r.Context(), uid, "external"); err != nil {
		slog.Warn("external model api: gateway revoke failed", "user_id", userID, "error", err)
		writeError(w, http.StatusBadGateway, "failed to revoke external virtual key")
		return
	}
	if _, err := h.DB.Exec(r.Context(), `DELETE FROM rdcloud_external_model_api_key WHERE user_id = $1`, uid); err != nil {
		slog.Warn("external model api: delete key failed", "user_id", userID, "error", err)
		writeError(w, http.StatusInternalServerError, "failed to delete external virtual key")
		return
	}
	out, err := h.externalModelAPIPayload(r.Context(), userID, userID, "")
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to load external model API configuration")
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// fp is the short key fingerprint used in gateway audit logs. Keep it aligned
// with fetch_gateway.fp() so logs can be correlated without storing raw keys.
func fp(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])[:10]
}
