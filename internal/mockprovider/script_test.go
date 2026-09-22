package mockprovider

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"llmgw/internal/testutil"
)

func TestScriptStepsThenDefaults(t *testing.T) {
	m := New(Options{})
	h := m.Handler()
	m.Script("m",
		map[string]string{HeaderStatus: "503", HeaderRetryAfter: "2"},
		map[string]string{HeaderStatus: "429"},
		map[string]string{}, // explicit success
	)
	want := []struct {
		status     int
		retryAfter string
	}{{503, "2"}, {429, ""}, {200, ""}, {200, ""}}
	for i, w := range want {
		rec := postOpenAI(t, h, oaiBody, nil)
		if rec.Code != w.status || rec.Header().Get("Retry-After") != w.retryAfter {
			t.Fatalf("call %d: status %d retry-after %q, want %d %q", i+1, rec.Code, rec.Header().Get("Retry-After"), w.status, w.retryAfter)
		}
	}
	if m.Calls("m") != 4 || m.Calls("other") != 0 {
		t.Errorf("calls = %d / %d", m.Calls("m"), m.Calls("other"))
	}
	// Scripts key on the model in the body, and apply to the Anthropic
	// endpoint too.
	m.Script("m", map[string]string{HeaderStatus: "529"})
	if rec := post(t, h, okBody, nil); rec.Code != 529 {
		t.Fatalf("anthropic scripted status = %d", rec.Code)
	}
	if rec := post(t, h, strings.Replace(okBody, `"model":"m"`, `"model":"z"`, 1), map[string]string{HeaderStatus: "503"}); rec.Code != 503 {
		t.Fatalf("own headers still apply to unscripted models: %d", rec.Code)
	}
	if m.Calls("m") != 5 || m.Calls("z") != 1 {
		t.Errorf("calls = %d / %d", m.Calls("m"), m.Calls("z"))
	}
}

func TestScriptAdminEndpoints(t *testing.T) {
	testutil.NoLeaks(t)
	srv := httptest.NewServer(Handler())
	defer srv.Close()
	resp, err := http.Post(srv.URL+"/mock/scripts", "application/json",
		strings.NewReader(`{"model":"m","steps":[{"X-Mock-Status":"503"},{}]}`))
	if err != nil || resp.StatusCode != http.StatusNoContent {
		t.Fatalf("scripts: %v %d", err, resp.StatusCode)
	}
	resp.Body.Close()
	for i, want := range []int{503, 200, 200} {
		req, _ := http.NewRequest(http.MethodPost, srv.URL+"/v1/chat/completions", strings.NewReader(oaiBody))
		req.Header.Set("Authorization", "Bearer k")
		resp, err := srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		if resp.StatusCode != want {
			t.Fatalf("call %d: %d want %d", i+1, resp.StatusCode, want)
		}
	}
	resp, err = http.Get(srv.URL + "/mock/calls?model=m")
	if err != nil {
		t.Fatal(err)
	}
	var out map[string]int
	_ = json.NewDecoder(resp.Body).Decode(&out)
	resp.Body.Close()
	if out["calls"] != 3 {
		t.Errorf("calls = %v", out)
	}
	resp, _ = http.Post(srv.URL+"/mock/scripts", "application/json", strings.NewReader(`{"steps":[]}`))
	resp.Body.Close()
	if resp.StatusCode != 400 {
		t.Errorf("missing model: %d", resp.StatusCode)
	}
}

func TestDrop(t *testing.T) {
	testutil.NoLeaks(t)
	srv := httptest.NewServer(Handler())
	defer srv.Close()
	do := func(path string, hdr map[string]string, body string) (*http.Response, error) {
		req, _ := http.NewRequest(http.MethodPost, srv.URL+path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer k")
		req.Header.Set("x-api-key", "k")
		for k, v := range hdr {
			req.Header.Set(k, v)
		}
		return srv.Client().Do(req)
	}
	for _, path := range []string{"/v1/chat/completions", "/v1/messages"} {
		body := oaiBody
		if path == "/v1/messages" {
			body = okBody
		}
		t.Run(path+" before-headers", func(t *testing.T) {
			resp, err := do(path, map[string]string{HeaderDrop: DropBeforeHeaders}, body)
			if err == nil {
				resp.Body.Close()
				t.Fatalf("expected a transport error, got status %d", resp.StatusCode)
			}
		})
		t.Run(path+" after-headers", func(t *testing.T) {
			resp, err := do(path, map[string]string{HeaderDrop: DropAfterHeaders}, body)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			raw, err := io.ReadAll(resp.Body)
			if resp.StatusCode != 200 || len(raw) != 0 || !errors.Is(err, io.ErrUnexpectedEOF) {
				t.Fatalf("status %d body %q err %v; want 200, empty, unexpected EOF", resp.StatusCode, raw, err)
			}
		})
	}
	if rec := postOpenAI(t, Handler(), oaiBody, map[string]string{HeaderDrop: "sometimes"}); rec.Code != 400 {
		t.Errorf("bad drop mode: %d", rec.Code)
	}
}
