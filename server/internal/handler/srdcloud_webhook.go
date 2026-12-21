package handler

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	obsmetrics "github.com/multica-ai/multica/server/internal/metrics"
	"github.com/multica-ai/multica/server/internal/middleware"
)

// SRD Cloud (研发云) message-center push ingress.
//
// Contract (《研发云消息事件接收开发指南》): HTTP POST with
// Content-Type application/cloudevents-batch+json whose body is a
// CloudEvents 1.0 batch — a JSON array of event objects. Response
// semantics from the message center:
//
//   - 2xx: correctly received, never re-sent.
//   - 4xx: recorded as an error, never re-sent.
//   - 5xx: retried until it stops being 5xx.
//
// When a subscription is created the message center first sends an empty
// batch (`[]`) as a reachability probe; it must get a plain 200. The
// contract carries no auth or signature headers — the token in the URL
// path IS the credential, exactly like the generic autopilot webhook.
//
// Unlike the generic ingress (one request = one delivery + synchronous
// admission), this endpoint persists one queued webhook_delivery PER EVENT
// and returns 200 immediately: a batch of N events would mean N
// synchronous admissions otherwise, and the sender only waits for 2xx.
// The database-leased worker re-checks trigger/autopilot state and
// event_filters per delivery and dispatches idempotently.

// maxSrdcloudWebhookBodyBytes caps the batch request body. A batch is
// naturally larger than a single generic webhook payload, so this sits
// above maxWebhookBodyBytes (256 KiB); 4 MiB still bounds what an attacker
// can push into delivery rows in one request.
const maxSrdcloudWebhookBodyBytes = 4 * 1024 * 1024

// maxSrdcloudBatchEvents caps the number of events accepted in one batch.
// Beyond this the INSERT loop would hold the request connection (and the
// sender's retry budget) for too long. 413 — the sender records the error
// and does not retry, which is the right outcome for a misconfigured
// oversized batch.
const maxSrdcloudBatchEvents = 1000

// cloudEventFields is the subset of the CloudEvents 1.0 spec this endpoint
// validates. Pointer fields distinguish "absent" from "present but empty".
// `data` is deliberately not modeled: the official examples are Debezium
// style CDC rows with wildly different shapes, so it is passed through
// raw.
type cloudEventFields struct {
	ID              string  `json:"id"`
	Source          string  `json:"source"`
	SpecVersion     string  `json:"specversion"`
	Type            string  `json:"type"`
	Subject         *string `json:"subject"`
	DataContentType *string `json:"datacontenttype"`
	Time            *string `json:"time"`
}

// validateSrdcloudCloudEvent enforces the required CloudEvents fields for
// one batch element. A non-string id/source/type also fails here via the
// json.Unmarshal type error — the sender's contract says strings.
func validateSrdcloudCloudEvent(idx int, raw json.RawMessage) error {
	var f cloudEventFields
	if err := json.Unmarshal(raw, &f); err != nil {
		return fmt.Errorf("event[%d]: invalid cloudevent: %w", idx, err)
	}
	if f.ID == "" {
		return fmt.Errorf("event[%d]: id is required", idx)
	}
	if f.Source == "" {
		return fmt.Errorf("event[%d]: source is required", idx)
	}
	if f.SpecVersion != "1.0" {
		return fmt.Errorf("event[%d]: specversion must be 1.0", idx)
	}
	if f.Type == "" {
		return fmt.Errorf("event[%d]: type is required", idx)
	}
	if f.Subject != nil && *f.Subject == "" {
		return fmt.Errorf("event[%d]: subject must not be empty when present", idx)
	}
	if f.DataContentType != nil && *f.DataContentType != "application/json" {
		return fmt.Errorf("event[%d]: datacontenttype must be application/json", idx)
	}
	// The guide requires RFC3339 when time is present; an empty string is
	// not a valid timestamp either. time.Parse accepts fractional seconds
	// and numeric offsets (2022-11-18T09:08:36.914+08:00).
	if f.Time != nil {
		if _, err := time.Parse(time.RFC3339, *f.Time); err != nil {
			return fmt.Errorf("event[%d]: time must be an RFC3339 timestamp", idx)
		}
	}
	return nil
}

// HandleSrdcloudWebhook is the public entry point for SRD Cloud
// message-center event pushes. It runs OUTSIDE the authenticated route
// group: the bearer token in the URL path IS the credential.
//
// Flow:
//
//  1. Per-IP rate limits. Overload answers 503 + Retry-After — NEVER 429:
//     the sender treats 4xx as a permanent error and would drop the batch.
//  2. Token lookup (shared with the generic ingress; no provider filter).
//     Unknown token → 404 + bad-credential debt.
//  3. Provider guard: only srdcloud triggers are served here; anything
//     else is a credential mismatch → 404 + bad-credential debt.
//  4. Read body (capped above the generic limit). Oversized → 413.
//  5. Parse as a JSON array. Non-array → 400. Empty batch is the
//     subscription-creation probe → 200 immediately, no DB writes.
//  6. Batch-size cap → 413.
//  7. Validate every event (atomic reject of the whole batch → 400): a
//     half-persisted batch cannot be rolled back cleanly, and a 400 tells
//     the sender to fix its payload instead of retrying.
//  8. Autopilot/workspace consistency (same rationale as the generic
//     ingress: webhook_delivery.workspace_id is NOT NULL).
//  9. Persist one queued delivery per event with dedupe_key source|id.
//     A mid-loop DB error → 500 so the sender retries the whole batch;
//     already-inserted events dedupe into duplicates on the retry.
//  10. Wake the delivery worker and return 200 {accepted, duplicates}.
func (h *Handler) HandleSrdcloudWebhook(w http.ResponseWriter, r *http.Request) {
	token := chi.URLParam(r, "token")
	if token == "" {
		writeError(w, http.StatusNotFound, "webhook not found")
		return
	}

	// 1. Rate limiting. See writeSrdcloudOverload for why overload is 503.
	ip := h.clientIPForRateLimit(r)
	if ip != "" && h.WebhookAbsoluteIPRateLimiter != nil && !h.WebhookAbsoluteIPRateLimiter.Allow(r.Context(), ip) {
		writeSrdcloudOverload(w, r, h.WebhookAbsoluteIPRateLimiter, ip, "absolute_ip", h.Metrics)
		return
	}
	if ip != "" && h.WebhookIPRateLimiter != nil && !slidingWindowLimiterCheck(r.Context(), h.WebhookIPRateLimiter, ip) {
		writeSrdcloudOverload(w, r, h.WebhookIPRateLimiter, ip, "bad_credential_ip", h.Metrics)
		return
	}

	// 2. Token lookup — same ErrNoRows-vs-DB-error split as the generic
	//    ingress: collapsing a transient DB blip into 404 would make the
	//    sender record a permanent error for a batch we never examined.
	trigRow, err := h.Queries.GetWebhookTriggerByToken(r.Context(), pgtype.Text{String: token, Valid: true})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			chargeWebhookBadCredentialDebt(r, h.WebhookIPRateLimiter, ip)
			writeError(w, http.StatusNotFound, "webhook not found")
			return
		}
		slog.Error("srdcloud webhook: token lookup failed", "error", err)
		writeError(w, http.StatusInternalServerError, "internal error")
		return
	}

	// 3. Provider guard. A generic/github trigger token hitting this route
	//    is a credential mismatch, not a different feature: charge the
	//    same bad-credential debt the 404 path charges and stay
	//    non-committal about what exists.
	if trigRow.Provider != "srdcloud" {
		chargeWebhookBadCredentialDebt(r, h.WebhookIPRateLimiter, ip)
		writeError(w, http.StatusNotFound, "webhook not found")
		return
	}

	middleware.SetWebhookTriggerID(r, uuidToString(trigRow.ID))

	// 4. Body size cap. MaxBytesReader stops mid-stream so an oversized
	//    batch is rejected before being fully buffered.
	r.Body = http.MaxBytesReader(w, r.Body, maxSrdcloudWebhookBodyBytes)
	body, err := io.ReadAll(r.Body)
	if err != nil {
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			writeError(w, http.StatusRequestEntityTooLarge, "payload too large")
			return
		}
		writeError(w, http.StatusBadRequest, "failed to read request body")
		return
	}
	body = stripBOM(body)

	// 5. The contract body is a JSON array of CloudEvents. json.RawMessage
	//    keeps each element's original bytes so raw_body stays byte-exact
	//    (replay/debugging) without re-marshalling.
	var batch []json.RawMessage
	if err := json.Unmarshal(body, &batch); err != nil {
		writeError(w, http.StatusBadRequest, "body must be a CloudEvents 1.0 batch (JSON array)")
		return
	}
	if len(batch) == 0 {
		// Subscription-creation probe: acknowledge without touching the DB.
		writeJSON(w, http.StatusOK, map[string]any{
			"status":     "accepted",
			"accepted":   0,
			"duplicates": 0,
		})
		return
	}

	// 6. Batch cap.
	if len(batch) > maxSrdcloudBatchEvents {
		writeError(w, http.StatusRequestEntityTooLarge,
			fmt.Sprintf("batch exceeds %d events", maxSrdcloudBatchEvents))
		return
	}

	// 7. Whole-batch validation before any INSERT (atomic reject → 400).
	for i, raw := range batch {
		if err := validateSrdcloudCloudEvent(i, raw); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
	}

	// 8. Autopilot/workspace consistency (mirrors the generic ingress).
	autopilot, err := h.Queries.GetAutopilot(r.Context(), trigRow.AutopilotID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			writeError(w, http.StatusNotFound, "webhook not found")
			return
		}
		slog.Error("srdcloud webhook: autopilot lookup failed",
			"error", err,
			"trigger_id", uuidToString(trigRow.ID),
		)
		writeError(w, http.StatusInternalServerError, "internal error")
		return
	}
	if uuidToString(autopilot.WorkspaceID) != uuidToString(trigRow.AutopilotWorkspaceID) {
		slog.Warn("srdcloud webhook: trigger workspace mismatch",
			"trigger_id", uuidToString(trigRow.ID),
			"autopilot_id", uuidToString(autopilot.ID),
		)
		writeError(w, http.StatusNotFound, "webhook not found")
		return
	}

	// 9. One queued delivery per event. dedupe_key = source|id gives
	//    at-least-once semantics with idempotent retries: the message
	//    center only re-sends after a 5xx, and any event already inserted
	//    by a partially-failed attempt becomes a duplicate on the retry.
	//    delivery.event carries the CloudEvent type (e.g.
	//    code.notify.ref-updated) so the delivery list reads like the
	//    sender's own vocabulary.
	contentType := r.Header.Get("Content-Type")
	if i := strings.Index(contentType, ";"); i >= 0 {
		contentType = strings.TrimSpace(contentType[:i])
	}
	selectedHeaders := selectedHeadersJSON(r.Header)
	accepted, duplicates := 0, 0
	for i, raw := range batch {
		var f cloudEventFields
		if err := json.Unmarshal(raw, &f); err != nil {
			// Unreachable after step 7; defensive only.
			writeError(w, http.StatusBadRequest, fmt.Sprintf("event[%d]: invalid cloudevent", i))
			return
		}
		_, dup, err := h.persistInboundDelivery(r, persistDeliveryInput{
			WorkspaceID:     autopilot.WorkspaceID,
			AutopilotID:     autopilot.ID,
			TriggerID:       trigRow.ID,
			Provider:        "srdcloud",
			Event:           f.Type,
			DedupeKey:       f.Source + "|" + f.ID,
			DedupeSource:    "cloudevents-source-id",
			SignatureStatus: sigStatusNotRequired,
			ContentType:     contentType,
			RawBody:         raw,
			SelectedHeaders: selectedHeaders,
		})
		if err != nil {
			// 500 → the sender retries the whole batch; per-event dedupe
			// makes the retry idempotent for everything already stored.
			slog.Error("srdcloud webhook: persist delivery failed",
				"error", err,
				"trigger_id", uuidToString(trigRow.ID),
				"event_index", i,
			)
			writeError(w, http.StatusInternalServerError, "internal error")
			return
		}
		if dup {
			duplicates++
		} else {
			accepted++
		}
	}

	// 10. Wake the worker and acknowledge.
	if h.WebhookDeliveryWorker != nil {
		h.WebhookDeliveryWorker.Notify()
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"status":     "accepted",
		"accepted":   accepted,
		"duplicates": duplicates,
	})
}

// chargeWebhookBadCredentialDebt charges the shared bad-credential IP
// budget for a request that presented a wrong or unknown webhook token.
// Shared by the srdcloud 404 and provider-mismatch paths so probing this
// route costs the same as probing the generic one.
func chargeWebhookBadCredentialDebt(r *http.Request, limiter WebhookRateLimiter, ip string) {
	if ip != "" && limiter != nil {
		limiter.Allow(r.Context(), ip)
	}
}

// writeSrdcloudOverload is the 503 variant of writeWebhookRateLimit. The
// SRD Cloud message center retries only on 5xx; a 429 would be recorded as
// a permanent error and the batch dropped, so overload must answer
// 503 Service Unavailable with a Retry-After hint.
func writeSrdcloudOverload(w http.ResponseWriter, r *http.Request, limiter WebhookRateLimiter, key, gate string, metrics *obsmetrics.BusinessMetrics) {
	retryAfter := time.Second
	if limiter != nil {
		if retry := slidingWindowLimiterRetryAfter(r.Context(), limiter, key); retry > 0 {
			retryAfter = retry
		}
	}
	seconds := int64((retryAfter + time.Second - 1) / time.Second)
	if seconds < 1 {
		seconds = 1
	}
	w.Header().Set("Retry-After", strconv.FormatInt(seconds, 10))
	metrics.RecordWebhookRateLimited(gate)
	writeError(w, http.StatusServiceUnavailable, "temporarily overloaded")
}
