package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// ── Fixture helpers ─────────────────────────────────────────────────────────

// postSrdcloudWebhook POSTs a CloudEvents batch to the srdcloud ingress with
// the contract Content-Type.
func postSrdcloudWebhook(t *testing.T, token string, body []byte) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest("POST", "/api/webhooks/srdcloud/"+token, bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/cloudevents-batch+json")
	req = withURLParam(req, "token", token)
	w := httptest.NewRecorder()
	testHandler.HandleSrdcloudWebhook(w, req)
	return w
}

// srdcloudEvent builds a minimal valid CloudEvent 1.0 element.
func srdcloudEvent(id, source, typ string) map[string]any {
	return map[string]any{
		"specversion": "1.0",
		"id":          id,
		"source":      source,
		"type":        typ,
	}
}

func mustMarshal(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return b
}

// setupSrdcloudTrigger creates an active autopilot with a webhook trigger
// whose provider is flipped to srdcloud — the state the 841 migration +
// trigger PATCH path produces in production.
func setupSrdcloudTrigger(t *testing.T, agentName string) (apID, triggerID, token string) {
	t.Helper()
	agentID := createWebhookTestAgent(t, agentName)
	apID = createWebhookTestAutopilot(t, agentID, "active", "run_only")
	trig := createWebhookTriggerViaHandler(t, apID)
	setTriggerProvider(t, trig.ID, "srdcloud")
	return apID, trig.ID, *trig.WebhookToken
}

type srdcloudDeliveryRow struct {
	ID              string
	Provider        string
	Event           string
	DedupeKey       string
	DedupeSource    string
	Status          string
	SignatureStatus string
	RawBody         []byte
}

// srdcloudDeliveries loads the webhook_delivery rows written for a trigger,
// oldest first.
func srdcloudDeliveries(t *testing.T, triggerID string) []srdcloudDeliveryRow {
	t.Helper()
	rows, err := testPool.Query(context.Background(), `
		SELECT id::text, provider, event, dedupe_key, dedupe_source,
		       status, signature_status, raw_body
		FROM webhook_delivery
		WHERE trigger_id = $1::uuid
		ORDER BY created_at, id
	`, triggerID)
	if err != nil {
		t.Fatalf("query deliveries: %v", err)
	}
	defer rows.Close()
	var out []srdcloudDeliveryRow
	for rows.Next() {
		var r srdcloudDeliveryRow
		if err := rows.Scan(&r.ID, &r.Provider, &r.Event, &r.DedupeKey, &r.DedupeSource,
			&r.Status, &r.SignatureStatus, &r.RawBody); err != nil {
			t.Fatalf("scan delivery: %v", err)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate deliveries: %v", err)
	}
	return out
}

func decodeSrdcloudResponse(t *testing.T, w *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d body=%s", w.Code, w.Body.String())
	}
	var resp map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	return resp
}

// setSrdcloudEventFilters writes event_filters directly in the PATCH
// handler's stored shape (JSON array of {event, actions?, conditions?}).
func setSrdcloudEventFilters(t *testing.T, triggerID string, filters []map[string]any) {
	t.Helper()
	b, err := json.Marshal(filters)
	if err != nil {
		t.Fatalf("marshal filters: %v", err)
	}
	if _, err := testPool.Exec(context.Background(),
		`UPDATE autopilot_trigger SET event_filters = $1 WHERE id = $2`, string(b), triggerID); err != nil {
		t.Fatalf("set event_filters: %v", err)
	}
}

// ── Tests ───────────────────────────────────────────────────────────────────

// The empty batch is the subscription-creation probe: it must be a plain 200
// and must not touch the database.
func TestSrdcloudWebhook_EmptyBatchProbe(t *testing.T) {
	_, triggerID, token := setupSrdcloudTrigger(t, "SrdcloudProbe Agent")

	w := postSrdcloudWebhook(t, token, []byte(`[]`))
	resp := decodeSrdcloudResponse(t, w)
	if resp["status"] != "accepted" || resp["accepted"] != float64(0) || resp["duplicates"] != float64(0) {
		t.Fatalf("probe response = %#v", resp)
	}
	if rows := srdcloudDeliveries(t, triggerID); len(rows) != 0 {
		t.Fatalf("probe must not persist deliveries, got %d", len(rows))
	}
}

func TestSrdcloudWebhook_RejectsNonArrayBody(t *testing.T) {
	_, _, token := setupSrdcloudTrigger(t, "SrdcloudNonArray Agent")

	w := postSrdcloudWebhook(t, token, []byte(`{"not":"an array"}`))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for non-array body, got %d body=%s", w.Code, w.Body.String())
	}
}

func TestSrdcloudWebhook_RejectsInvalidEvents(t *testing.T) {
	_, _, token := setupSrdcloudTrigger(t, "SrdcloudInvalid Agent")

	cases := []struct {
		name string
		mut  func(map[string]any)
	}{
		{"missing id", func(e map[string]any) { delete(e, "id") }},
		{"empty id", func(e map[string]any) { e["id"] = "" }},
		{"missing source", func(e map[string]any) { delete(e, "source") }},
		{"missing specversion", func(e map[string]any) { delete(e, "specversion") }},
		{"wrong specversion", func(e map[string]any) { e["specversion"] = "0.3" }},
		{"missing type", func(e map[string]any) { delete(e, "type") }},
		{"empty subject", func(e map[string]any) { e["subject"] = "" }},
		{"non-json datacontenttype", func(e map[string]any) { e["datacontenttype"] = "text/plain" }},
		{"invalid time", func(e map[string]any) { e["time"] = "2022-11-18 09:08:36" }},
		{"empty time", func(e map[string]any) { e["time"] = "" }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ev := srdcloudEvent("id-1", "/srdcloud/test", "code.notify.ref-updated")
			tc.mut(ev)
			w := postSrdcloudWebhook(t, token, mustMarshal(t, []any{ev}))
			if w.Code != http.StatusBadRequest {
				t.Fatalf("expected 400, got %d body=%s", w.Code, w.Body.String())
			}
		})
	}
}

func TestSrdcloudWebhook_RejectsOversizedBody(t *testing.T) {
	_, _, token := setupSrdcloudTrigger(t, "SrdcloudBigBody Agent")

	big := bytes.Repeat([]byte(" "), maxSrdcloudWebhookBodyBytes+1)
	w := postSrdcloudWebhook(t, token, big)
	if w.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("expected 413, got %d body=%s", w.Code, w.Body.String())
	}
}

func TestSrdcloudWebhook_RejectsOversizedBatch(t *testing.T) {
	_, _, token := setupSrdcloudTrigger(t, "SrdcloudOversize Agent")

	batch := make([]map[string]any, maxSrdcloudBatchEvents+1)
	for i := range batch {
		batch[i] = srdcloudEvent(fmt.Sprintf("id-%d", i), "/srdcloud/proj", "code.notify.ref-updated")
	}
	w := postSrdcloudWebhook(t, token, mustMarshal(t, batch))
	if w.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("expected 413, got %d body=%s", w.Code, w.Body.String())
	}
}

func TestSrdcloudWebhook_PersistsOneDeliveryPerEvent(t *testing.T) {
	_, triggerID, token := setupSrdcloudTrigger(t, "SrdcloudBatch Agent")

	raw := mustMarshal(t, []any{
		srdcloudEvent("id-1", "/srdcloud/proj-a", "code.notify.ref-updated"),
		srdcloudEvent("id-2", "/srdcloud/proj-a", "code.notify.mr-created"),
	})
	resp := decodeSrdcloudResponse(t, postSrdcloudWebhook(t, token, raw))
	if resp["status"] != "accepted" || resp["accepted"] != float64(2) || resp["duplicates"] != float64(0) {
		t.Fatalf("batch response = %#v", resp)
	}

	rows := srdcloudDeliveries(t, triggerID)
	if len(rows) != 2 {
		t.Fatalf("expected 2 deliveries, got %d", len(rows))
	}
	want := []struct{ event, dedupe string }{
		{"code.notify.ref-updated", "/srdcloud/proj-a|id-1"},
		{"code.notify.mr-created", "/srdcloud/proj-a|id-2"},
	}
	var origBatch []json.RawMessage
	if err := json.Unmarshal(raw, &origBatch); err != nil {
		t.Fatalf("split original batch: %v", err)
	}
	for i, row := range rows {
		if row.Provider != "srdcloud" {
			t.Errorf("row %d provider = %q", i, row.Provider)
		}
		if row.Status != deliveryStatusQueued {
			t.Errorf("row %d status = %q, want queued", i, row.Status)
		}
		if row.SignatureStatus != sigStatusNotRequired {
			t.Errorf("row %d signature_status = %q, want %q", i, row.SignatureStatus, sigStatusNotRequired)
		}
		if row.DedupeSource != "cloudevents-source-id" {
			t.Errorf("row %d dedupe_source = %q", i, row.DedupeSource)
		}
		if row.Event != want[i].event || row.DedupeKey != want[i].dedupe {
			t.Errorf("row %d = %q/%q, want %q/%q", i, row.Event, row.DedupeKey, want[i].event, want[i].dedupe)
		}
		if string(row.RawBody) != string(origBatch[i]) {
			t.Errorf("row %d raw_body = %q, want original event bytes %q", i, row.RawBody, origBatch[i])
		}
	}
}

// The message center only re-sends after a 5xx. A resent batch must dedupe
// into duplicates instead of double-firing.
func TestSrdcloudWebhook_DedupesResentBatch(t *testing.T) {
	_, triggerID, token := setupSrdcloudTrigger(t, "SrdcloudDedupe Agent")

	raw := mustMarshal(t, []any{srdcloudEvent("id-1", "/srdcloud/proj", "code.notify.ref-updated")})
	resp := decodeSrdcloudResponse(t, postSrdcloudWebhook(t, token, raw))
	if resp["accepted"] != float64(1) || resp["duplicates"] != float64(0) {
		t.Fatalf("first response = %#v", resp)
	}
	resp = decodeSrdcloudResponse(t, postSrdcloudWebhook(t, token, raw))
	if resp["accepted"] != float64(0) || resp["duplicates"] != float64(1) {
		t.Fatalf("resend response = %#v", resp)
	}
	if rows := srdcloudDeliveries(t, triggerID); len(rows) != 1 {
		t.Fatalf("resend must not add deliveries, got %d", len(rows))
	}
}

func TestSrdcloudWebhook_WorkerDispatchesDelivery(t *testing.T) {
	_, triggerID, token := setupSrdcloudTrigger(t, "SrdcloudWorker Agent")

	w := postSrdcloudWebhook(t, token, mustMarshal(t, []any{
		srdcloudEvent("id-1", "/srdcloud/proj", "code.notify.ref-updated"),
	}))
	rows := srdcloudDeliveries(t, triggerID)
	if w.Code != http.StatusOK || len(rows) != 1 {
		t.Fatalf("expected 1 queued delivery, got %d (http %d)", len(rows), w.Code)
	}

	delivery := processQueuedWebhookDelivery(t, rows[0].ID)
	if delivery.Status != deliveryStatusDispatched || !delivery.AutopilotRunID.Valid {
		t.Fatalf("expected worker dispatch, got status=%s run_valid=%v", delivery.Status, delivery.AutopilotRunID.Valid)
	}
}

func TestSrdcloudWebhook_UnknownToken404(t *testing.T) {
	w := postSrdcloudWebhook(t, "awt_nonexistent0000000000000", []byte(`[]`))
	if w.Code != http.StatusNotFound {
		t.Fatalf("expected 404, got %d body=%s", w.Code, w.Body.String())
	}
}

// A generic-provider trigger token must not be accepted by the srdcloud
// ingress (credential mismatch, not a different feature).
func TestSrdcloudWebhook_GenericProviderTokenRejected(t *testing.T) {
	agentID := createWebhookTestAgent(t, "SrdcloudGenGuard Agent")
	apID := createWebhookTestAutopilot(t, agentID, "active", "run_only")
	trig := createWebhookTriggerViaHandler(t, apID) // provider stays generic

	w := postSrdcloudWebhook(t, *trig.WebhookToken, []byte(`[]`))
	if w.Code != http.StatusNotFound {
		t.Fatalf("expected 404, got %d body=%s", w.Code, w.Body.String())
	}
}

// Reverse guard: a srdcloud trigger token must not be accepted by the
// generic ingress.
func TestSrdcloudWebhook_GenericEndpointRejectsSrdcloudToken(t *testing.T) {
	_, _, token := setupSrdcloudTrigger(t, "SrdcloudRevGuard Agent")

	w := postWebhook(t, token, map[string]any{"hello": "world"}, nil)
	if w.Code != http.StatusNotFound {
		t.Fatalf("expected 404, got %d body=%s", w.Code, w.Body.String())
	}
}

// Overload must answer 503 + Retry-After — never 429: the sender treats 4xx
// as a permanent error and would drop the batch.
func TestSrdcloudWebhook_OverloadReturns503(t *testing.T) {
	_, _, token := setupSrdcloudTrigger(t, "SrdcloudOverload Agent")

	prev := testHandler.WebhookAbsoluteIPRateLimiter
	testHandler.WebhookAbsoluteIPRateLimiter = NewMemoryWebhookRateLimiter(WebhookRateLimit{Limit: 1, Window: time.Minute})
	t.Cleanup(func() { testHandler.WebhookAbsoluteIPRateLimiter = prev })

	if w := postSrdcloudWebhook(t, token, []byte(`[]`)); w.Code != http.StatusOK {
		t.Fatalf("first request should pass, got %d body=%s", w.Code, w.Body.String())
	}
	w := postSrdcloudWebhook(t, token, []byte(`[]`))
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("overload must be 503, got %d body=%s", w.Code, w.Body.String())
	}
	if w.Header().Get("Retry-After") == "" {
		t.Error("503 must carry Retry-After")
	}
}

// A fully-populated CloudEvent — every optional field present and valid,
// including the guide's RFC3339 time with fractional seconds and a numeric
// offset — must be accepted.
func TestSrdcloudWebhook_AcceptsFullCloudEvent(t *testing.T) {
	_, triggerID, token := setupSrdcloudTrigger(t, "SrdcloudFull Agent")

	ev := srdcloudEvent("id-1", "/srdcloud/proj", "code.notify.ref-updated")
	ev["time"] = "2022-11-18T09:08:36.914+08:00"
	ev["subject"] = "ref-updated"
	ev["cursor"] = "1-12023"
	ev["previouseventtypes"] = "code.notify.ref-created"
	ev["datacontenttype"] = "application/json"
	ev["data"] = map[string]any{
		"refupdate": map[string]any{
			"project": "pThroughTest/spThroughTest02/ruby2",
			"refname": "refs/changes/17/2417/1",
		},
		"type": "ref-updated",
	}
	resp := decodeSrdcloudResponse(t, postSrdcloudWebhook(t, token, mustMarshal(t, []any{ev})))
	if resp["accepted"] != float64(1) || resp["duplicates"] != float64(0) {
		t.Fatalf("full event response = %#v", resp)
	}
	if rows := srdcloudDeliveries(t, triggerID); len(rows) != 1 {
		t.Fatalf("expected 1 delivery, got %d", len(rows))
	}
}

// CloudEvents types are dotted ("code.notify.ref-updated"). A filter naming
// the full registered type must match it verbatim: pre-fix the matcher split
// it into name="code" / action="notify.ref-updated" and ignored every
// delivery on a filtered trigger.
func TestSrdcloudWebhook_EventFilterFullType(t *testing.T) {
	_, triggerID, token := setupSrdcloudTrigger(t, "SrdcloudFilter Agent")
	setSrdcloudEventFilters(t, triggerID, []map[string]any{
		{"event": "code.notify.ref-updated"},
	})

	w := postSrdcloudWebhook(t, token, mustMarshal(t, []any{
		srdcloudEvent("id-1", "/srdcloud/proj", "code.notify.ref-updated"),
		srdcloudEvent("id-2", "/srdcloud/proj", "code.notify.mr-created"),
	}))
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d body=%s", w.Code, w.Body.String())
	}
	rows := srdcloudDeliveries(t, triggerID)
	if len(rows) != 2 {
		t.Fatalf("expected 2 deliveries, got %d", len(rows))
	}

	match := processQueuedWebhookDelivery(t, rows[0].ID)
	if match.Status != deliveryStatusDispatched || !match.AutopilotRunID.Valid {
		t.Fatalf("declared full type must dispatch, got status=%s reason=%s", match.Status, match.ReasonCode.String)
	}
	other := processQueuedWebhookDelivery(t, rows[1].ID)
	if other.Status != deliveryStatusIgnored || other.ReasonCode.String != "event_filtered" {
		t.Fatalf("undeclared type must be ignored as event_filtered, got status=%s reason=%s", other.Status, other.ReasonCode.String)
	}
}

// Payload conditions walk the stored CloudEvent object, so a filter can
// narrow on data.* fields such as the affected project.
func TestSrdcloudWebhook_EventFilterConditions(t *testing.T) {
	_, triggerID, token := setupSrdcloudTrigger(t, "SrdcloudCond Agent")
	setSrdcloudEventFilters(t, triggerID, []map[string]any{
		{
			"event": "code.notify.ref-updated",
			"conditions": []map[string]any{
				{"path": "data.refupdate.project", "op": "equals", "value": "proj-a"},
			},
		},
	})

	matching := srdcloudEvent("id-1", "/srdcloud/proj", "code.notify.ref-updated")
	matching["data"] = map[string]any{"refupdate": map[string]any{"project": "proj-a"}}
	other := srdcloudEvent("id-2", "/srdcloud/proj", "code.notify.ref-updated")
	other["data"] = map[string]any{"refupdate": map[string]any{"project": "proj-b"}}

	w := postSrdcloudWebhook(t, token, mustMarshal(t, []any{matching, other}))
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d body=%s", w.Code, w.Body.String())
	}
	rows := srdcloudDeliveries(t, triggerID)
	if len(rows) != 2 {
		t.Fatalf("expected 2 deliveries, got %d", len(rows))
	}
	hit := processQueuedWebhookDelivery(t, rows[0].ID)
	if hit.Status != deliveryStatusDispatched {
		t.Fatalf("matching condition must dispatch, got status=%s reason=%s", hit.Status, hit.ReasonCode.String)
	}
	miss := processQueuedWebhookDelivery(t, rows[1].ID)
	if miss.Status != deliveryStatusIgnored || miss.ReasonCode.String != "payload_filtered" {
		t.Fatalf("failing condition must be ignored as payload_filtered, got status=%s reason=%s", miss.Status, miss.ReasonCode.String)
	}
}

// The push contract carries no signature headers: setting a signing secret
// on a srdcloud trigger must be rejected instead of stored-and-ignored.
// Clearing stays allowed.
func TestSrdcloudWebhook_SigningSecretRejected(t *testing.T) {
	apID, triggerID, _ := setupSrdcloudTrigger(t, "SrdcloudSecret Agent")

	put := func(secret string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		req := newRequest("PUT", fmt.Sprintf("/api/autopilots/%s/triggers/%s/signing-secret", apID, triggerID), map[string]any{
			"signing_secret": secret,
		})
		req = withURLParams(req, "id", apID, "triggerId", triggerID)
		testHandler.SetAutopilotTriggerSigningSecret(w, req)
		return w
	}

	if w := put(testSigningSecret); w.Code != http.StatusBadRequest {
		t.Fatalf("setting a secret on srdcloud must be 400, got %d body=%s", w.Code, w.Body.String())
	}
	if w := put(""); w.Code != http.StatusOK {
		t.Fatalf("clearing the secret must stay allowed, got %d body=%s", w.Code, w.Body.String())
	}
}
