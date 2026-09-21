package auth

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"llmgw/internal/openai"
	"llmgw/internal/store"
)

type fakeAuth struct {
	valid string
	err   error
	seen  []string
}

func (f *fakeAuth) LookupKey(_ context.Context, plaintext string) (store.Key, error) {
	f.seen = append(f.seen, plaintext)
	if f.err != nil {
		return store.Key{}, f.err
	}
	if plaintext == f.valid {
		return store.Key{ID: 42, Name: "ok"}, nil
	}
	return store.Key{}, store.ErrKeyNotFound
}

func TestMiddleware(t *testing.T) {
	cases := []struct {
		name       string
		header     string
		lookupErr  error
		wantStatus int
		wantCode   string
	}{
		{"no header", "", nil, 401, "invalid_api_key"},
		{"basic scheme", "Basic abc", nil, 401, "invalid_api_key"},
		{"bearer empty", "Bearer ", nil, 401, "invalid_api_key"},
		{"unknown key", "Bearer llmgw_nope", nil, 401, "invalid_api_key"},
		{"valid", "Bearer llmgw_good", nil, 200, ""},
		{"valid lowercase scheme", "bearer llmgw_good", nil, 200, ""},
		{"lookup failure is 500 not 401", "Bearer llmgw_good", errors.New("db down"), 500, "auth_unavailable"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fa := &fakeAuth{valid: "llmgw_good", err: tc.lookupErr}
			var logs bytes.Buffer
			var gotKey store.Key
			called := false
			h := Middleware(fa, slog.New(slog.NewJSONHandler(&logs, nil)), http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				called = true
				gotKey, _ = KeyFrom(r.Context())
			}))
			req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
			if tc.header != "" {
				req.Header.Set("Authorization", tc.header)
			}
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)

			if rec.Code != tc.wantStatus {
				t.Fatalf("status %d, want %d: %s", rec.Code, tc.wantStatus, rec.Body)
			}
			if tc.wantStatus == 200 {
				if !called || gotKey.ID != 42 {
					t.Fatalf("downstream called=%v key=%+v", called, gotKey)
				}
				return
			}
			if called {
				t.Fatal("downstream must not run on auth failure")
			}
			var e openai.ErrorBody
			if err := json.Unmarshal(rec.Body.Bytes(), &e); err != nil || e.Error.Code == nil || *e.Error.Code != tc.wantCode {
				t.Fatalf("body = %s", rec.Body)
			}
			if bytes.Contains(logs.Bytes(), []byte("llmgw_good")) {
				t.Fatal("plaintext key leaked into logs")
			}
		})
	}
}
