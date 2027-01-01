package proxy

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
)

func TestRewriteModelInRequestAndModelsList(t *testing.T) {
	var receivedBody []byte
	var receivedContentLength int64
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var err error
		receivedBody, err = io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read upstream body: %v", err)
		}
		receivedContentLength = r.ContentLength
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer upstream.Close()

	targetURL, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatalf("parse upstream URL: %v", err)
	}

	handler := newProxyHandler(
		targetURL,
		[]string{"gpt-4o", "claude-3-5-sonnet"},
		map[string]string{
			"gpt-4o":  "deepseek-chat",
			"o1-mini": "deepseek-reasoner",
		},
	)

	// 1. Mapped model should be rewritten in JSON body with updated Content-Length.
	reqPayload := `{"model":"gpt-4o","messages":[{"role":"user","content":"hello"}],"temperature":0.7}`
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewBufferString(reqPayload))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	var got map[string]interface{}
	if err := json.Unmarshal(receivedBody, &got); err != nil {
		t.Fatalf("unmarshal upstream body: %v (raw=%q)", err, string(receivedBody))
	}
	if got["model"] != "deepseek-chat" {
		t.Fatalf("expected mapped model %q, got %v", "deepseek-chat", got["model"])
	}
	if got["temperature"] != 0.7 {
		t.Fatalf("expected temperature 0.7 to be preserved, got %v", got["temperature"])
	}
	if receivedContentLength != int64(len(receivedBody)) {
		t.Fatalf("expected Content-Length %d, got %d", len(receivedBody), receivedContentLength)
	}

	// 2. Unmapped model should be forwarded unchanged.
	unmappedPayload := `{"model":"claude-3-5-sonnet","messages":[]}`
	req2 := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewBufferString(unmappedPayload))
	req2.Header.Set("Content-Type", "application/json")
	rec2 := httptest.NewRecorder()
	handler.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusOK {
		t.Fatalf("expected 200 for unmapped model, got %d", rec2.Code)
	}
	var got2 map[string]interface{}
	if err := json.Unmarshal(receivedBody, &got2); err != nil {
		t.Fatalf("unmarshal unmapped upstream body: %v", err)
	}
	if got2["model"] != "claude-3-5-sonnet" {
		t.Fatalf("expected unmapped model to stay %q, got %v", "claude-3-5-sonnet", got2["model"])
	}

	// 3. GET /v1/models should include both configured models and mapped alias keys without duplicates.
	req3 := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	rec3 := httptest.NewRecorder()
	handler.ServeHTTP(rec3, req3)
	if rec3.Code != http.StatusOK {
		t.Fatalf("expected 200 from /v1/models, got %d", rec3.Code)
	}
	var listResp struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec3.Body.Bytes(), &listResp); err != nil {
		t.Fatalf("unmarshal /v1/models: %v", err)
	}
	seen := map[string]int{}
	for _, m := range listResp.Data {
		seen[m.ID]++
	}
	for _, want := range []string{"gpt-4o", "claude-3-5-sonnet", "o1-mini"} {
		if seen[want] != 1 {
			t.Fatalf("expected model %q exactly once in /v1/models, got %+v", want, seen)
		}
	}
}
