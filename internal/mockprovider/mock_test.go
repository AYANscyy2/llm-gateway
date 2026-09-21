package mockprovider

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func post(t *testing.T, h http.Handler, body string, hdr map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body))
	req.Header.Set("x-api-key", "k")
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

const okBody = `{"model":"m","max_tokens":10,"system":"be brief","messages":[{"role":"user","content":"hi there"}]}`

func TestAnthropicMessages(t *testing.T) {
	h := Handler()
	cases := []struct {
		name       string
		body       string
		hdr        map[string]string
		wantStatus int
		wantOut    int
		wantStop   string
	}{
		{"default", okBody, nil, 200, 8, "end_turn"},
		{"output tokens + stop reason", okBody, map[string]string{HeaderOutputTokens: "3", HeaderStopReason: "max_tokens"}, 200, 3, "max_tokens"},
		{"forced 429", okBody, map[string]string{HeaderStatus: "429"}, 429, 0, ""},
		{"forced 503", okBody, map[string]string{HeaderStatus: "503"}, 503, 0, ""},
		{"bad control", okBody, map[string]string{HeaderStopReason: "nope"}, 400, 0, ""},
		{"missing max_tokens", `{"model":"m","messages":[{"role":"user","content":"x"}]}`, nil, 400, 0, ""},
		{"invalid json", `{`, nil, 400, 0, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := post(t, h, tc.body, tc.hdr)
			if rec.Code != tc.wantStatus {
				t.Fatalf("status %d, want %d: %s", rec.Code, tc.wantStatus, rec.Body)
			}
			if tc.wantStatus != 200 {
				var e map[string]any
				if err := json.Unmarshal(rec.Body.Bytes(), &e); err != nil || e["type"] != "error" {
					t.Fatalf("expected anthropic error body, got %s", rec.Body)
				}
				return
			}
			var resp anthropicResponse
			if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
				t.Fatal(err)
			}
			if resp.Usage.OutputTokens != tc.wantOut || len(strings.Fields(resp.Content[0].Text)) != tc.wantOut {
				t.Errorf("output tokens = %d / %q, want %d", resp.Usage.OutputTokens, resp.Content[0].Text, tc.wantOut)
			}
			if resp.StopReason != tc.wantStop {
				t.Errorf("stop_reason = %q, want %q", resp.StopReason, tc.wantStop)
			}
			if resp.Usage.InputTokens != 4 { // "be brief" + "hi there"
				t.Errorf("input_tokens = %d, want 4", resp.Usage.InputTokens)
			}
		})
	}
}

func TestMissingAPIKey(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(okBody))
	rec := httptest.NewRecorder()
	Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status %d, want 401", rec.Code)
	}
}
