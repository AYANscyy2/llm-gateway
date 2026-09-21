package middleware

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestRequestID(t *testing.T) {
	cases := []struct {
		name     string
		incoming string
		wantSame bool
	}{
		{"generated when absent", "", false},
		{"honored when present", "abc-123", true},
		{"regenerated when too long", string(bytes.Repeat([]byte("x"), 200)), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var seen string
			h := RequestID(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				seen = RequestIDFrom(r.Context())
			}))
			req := httptest.NewRequest(http.MethodGet, "/", nil)
			if tc.incoming != "" {
				req.Header.Set(HeaderRequestID, tc.incoming)
			}
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)

			echoed := rec.Header().Get(HeaderRequestID)
			if echoed == "" || seen == "" {
				t.Fatalf("missing id: header=%q ctx=%q", echoed, seen)
			}
			if echoed != seen {
				t.Fatalf("header %q != ctx %q", echoed, seen)
			}
			if tc.wantSame && echoed != tc.incoming {
				t.Fatalf("got %q, want incoming %q", echoed, tc.incoming)
			}
			if !tc.wantSame && echoed == tc.incoming {
				t.Fatalf("expected a fresh id, got incoming %q", echoed)
			}
		})
	}
}

func TestAccessLogCarriesRequestID(t *testing.T) {
	var buf bytes.Buffer
	logger := slog.New(NewJSONHandler(&buf))

	h := RequestID(AccessLog(logger, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		logger.InfoContext(r.Context(), "inside handler")
		w.WriteHeader(http.StatusTeapot)
	})))
	req := httptest.NewRequest(http.MethodPost, "/v1/x", nil)
	req.Header.Set(HeaderRequestID, "rid-1")
	h.ServeHTTP(httptest.NewRecorder(), req)

	lines := bytes.Split(bytes.TrimSpace(buf.Bytes()), []byte("\n"))
	if len(lines) != 2 {
		t.Fatalf("want 2 log lines, got %d: %s", len(lines), buf.String())
	}
	for _, line := range lines {
		var rec map[string]any
		if err := json.Unmarshal(line, &rec); err != nil {
			t.Fatalf("bad json %q: %v", line, err)
		}
		if rec["request_id"] != "rid-1" {
			t.Errorf("line %s missing request_id", line)
		}
	}
	var access map[string]any
	_ = json.Unmarshal(lines[1], &access)
	if access["status"] != float64(http.StatusTeapot) || access["method"] != "POST" {
		t.Errorf("access line = %s", lines[1])
	}
	if d, ok := access["duration"].(string); !ok || !strings.HasSuffix(d, "s") {
		t.Errorf("duration should be a string like \"12µs\", got %v", access["duration"])
	}
}
