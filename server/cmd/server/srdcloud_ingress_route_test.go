package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/multica-ai/multica/server/internal/analytics"
	"github.com/multica-ai/multica/server/internal/events"
	"github.com/multica-ai/multica/server/internal/realtime"
)

// The shared subscription URL (/api/webhooks/srdcloud/ingress) is registered
// right after the per-token wildcard (/api/webhooks/srdcloud/{token}). chi
// gives static segments precedence over params regardless of registration
// order, so an empty-batch probe to /ingress must hit the global ingress
// handler and return 200 without ever trying to look up "ingress" as a token.
func TestSrdcloudIngressStaticRoutePriority(t *testing.T) {
	router := NewRouter(nil, realtime.NewHub(), events.New(), analytics.NoopClient{}, nil)

	req := httptest.NewRequest(http.MethodPost, "/api/webhooks/srdcloud/ingress", bytes.NewReader([]byte(`[]`)))
	req.Header.Set("Content-Type", "application/cloudevents-batch+json")
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d; body=%s", rec.Code, http.StatusOK, rec.Body.String())
	}
	var resp map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if resp["status"] != "accepted" || resp["accepted"] != float64(0) {
		t.Fatalf("unexpected response (likely routed to {token} handler): %#v", resp)
	}
}
