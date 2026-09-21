package mockprovider

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"llmgw/internal/sse"
	"llmgw/internal/testutil"
)

const oaiBody = `{"model":"m","max_tokens":10,"messages":[{"role":"system","content":"be brief"},{"role":"user","content":"hi there"}]}`

func postOpenAI(t *testing.T, h http.Handler, body string, hdr map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer k")
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestOpenAIChatCompletions(t *testing.T) {
	h := Handler()
	cases := []struct {
		name       string
		body       string
		hdr        map[string]string
		wantStatus int
		wantOut    int
		wantFinish string
		wantType   string
	}{
		{"default", oaiBody, nil, 200, 8, "stop", ""},
		{"output tokens + length", oaiBody, map[string]string{HeaderOutputTokens: "3", HeaderStopReason: "max_tokens"}, 200, 3, "length", ""},
		{"forced 429", oaiBody, map[string]string{HeaderStatus: "429"}, 429, 0, "", "rate_limit_error"},
		{"forced 503", oaiBody, map[string]string{HeaderStatus: "503"}, 503, 0, "", "server_error"},
		{"forced 401", oaiBody, map[string]string{HeaderStatus: "401"}, 401, 0, "", "invalid_request_error"},
		{"bad control", oaiBody, map[string]string{HeaderStatus: "abc"}, 400, 0, "", "invalid_request_error"},
		{"no messages", `{"model":"m","messages":[]}`, nil, 400, 0, "", "invalid_request_error"},
		{"invalid json", `{`, nil, 400, 0, "", "invalid_request_error"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := postOpenAI(t, h, tc.body, tc.hdr)
			if rec.Code != tc.wantStatus {
				t.Fatalf("status %d, want %d: %s", rec.Code, tc.wantStatus, rec.Body)
			}
			if tc.wantStatus != 200 {
				var e struct {
					Error struct{ Type string }
				}
				if err := json.Unmarshal(rec.Body.Bytes(), &e); err != nil || e.Error.Type != tc.wantType {
					t.Fatalf("error body = %s, want type %q", rec.Body, tc.wantType)
				}
				return
			}
			var resp struct {
				Object  string
				Model   string
				Choices []struct {
					Message      struct{ Role, Content string }
					FinishReason string `json:"finish_reason"`
				}
				Usage openaiUsage
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
				t.Fatal(err)
			}
			if resp.Object != "chat.completion" || resp.Model != "m" || len(resp.Choices) != 1 {
				t.Fatalf("shape = %+v", resp)
			}
			if got := len(strings.Fields(resp.Choices[0].Message.Content)); got != tc.wantOut || resp.Usage.CompletionTokens != tc.wantOut {
				t.Errorf("output = %d words / %d tokens, want %d", got, resp.Usage.CompletionTokens, tc.wantOut)
			}
			if resp.Choices[0].FinishReason != tc.wantFinish {
				t.Errorf("finish_reason = %q, want %q", resp.Choices[0].FinishReason, tc.wantFinish)
			}
			if resp.Usage.PromptTokens != 4 || resp.Usage.TotalTokens != 4+tc.wantOut {
				t.Errorf("usage = %+v", resp.Usage)
			}
		})
	}
}

func TestOpenAIMissingBearer(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(oaiBody))
	rec := httptest.NewRecorder()
	Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status %d, want 401", rec.Code)
	}
}

func openaiEvents(t *testing.T, srv *httptest.Server, body string, hdr map[string]string) []string {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/v1/chat/completions", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer k")
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 || resp.Header.Get("Content-Type") != "text/event-stream" {
		t.Fatalf("status %d content-type %q", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
	r := sse.NewReader(resp.Body)
	var out []string
	for {
		ev, err := r.Next()
		if err == io.EOF {
			return out
		}
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, ev.Data)
	}
}

// kind classifies a data payload the way the adapter would.
func kind(data string) string {
	if data == "[DONE]" {
		return "done"
	}
	var p struct {
		Error   *json.RawMessage
		Usage   *json.RawMessage
		Choices []struct {
			Delta        map[string]any
			FinishReason *string `json:"finish_reason"`
		}
	}
	if err := json.Unmarshal([]byte(data), &p); err != nil {
		return "bad"
	}
	switch {
	case p.Error != nil:
		return "error"
	case len(p.Choices) == 0 && p.Usage != nil:
		return "usage"
	case p.Choices[0].FinishReason != nil:
		return "finish:" + *p.Choices[0].FinishReason
	case p.Choices[0].Delta["role"] != nil:
		return "role"
	default:
		return "delta"
	}
}

func TestOpenAIStream(t *testing.T) {
	testutil.NoLeaks(t)
	srv := httptest.NewServer(Handler())
	defer srv.Close()
	stream := strings.Replace(oaiBody, `"model":"m",`, `"model":"m","stream":true,`, 1)
	withUsage := strings.Replace(stream, `"stream":true,`, `"stream":true,"stream_options":{"include_usage":true},`, 1)

	cases := []struct {
		name string
		body string
		hdr  map[string]string
		want string
	}{
		{"default no usage", stream, map[string]string{HeaderOutputTokens: "2"}, "role delta delta finish:stop done"},
		{"include_usage", withUsage, map[string]string{HeaderOutputTokens: "2"}, "role delta delta finish:stop usage done"},
		{"length", withUsage, map[string]string{HeaderOutputTokens: "1", HeaderStopReason: "max_tokens"}, "role delta finish:length usage done"},
		{"fail after 1", stream, map[string]string{HeaderOutputTokens: "3", HeaderFailAfter: "1"}, "role delta error"},
		{"fail after 0", stream, map[string]string{HeaderOutputTokens: "3", HeaderFailAfter: "0"}, "role error"},
		{"fail before finish", stream, map[string]string{HeaderOutputTokens: "2", HeaderFailAfter: "2"}, "role delta delta error"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			evs := openaiEvents(t, srv, tc.body, tc.hdr)
			kinds := make([]string, len(evs))
			for i, e := range evs {
				kinds[i] = kind(e)
			}
			if got := strings.Join(kinds, " "); got != tc.want {
				t.Fatalf("events\n got %s\nwant %s", got, tc.want)
			}
		})
	}
}
