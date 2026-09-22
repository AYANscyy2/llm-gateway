package openaicompat

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"llmgw/internal/mockprovider"
	"llmgw/internal/provider"
)

func TestEmbed(t *testing.T) {
	var mu sync.Mutex
	var seen map[string]any
	var seenAuth string
	inject := map[string]string{}
	mock := mockprovider.New(mockprovider.Options{}).Handler()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(bytes.NewReader(raw))
		mu.Lock()
		seenAuth = r.Header.Get("Authorization")
		seen = nil
		_ = json.Unmarshal(raw, &seen)
		for k, v := range inject {
			r.Header.Set(k, v)
		}
		mu.Unlock()
		mock.ServeHTTP(w, r)
	}))
	defer srv.Close()
	c := New(srv.URL, "secret", time.Second)

	emb, err := c.Embed(context.Background(), "emb-model", "@group=g one two", 64)
	if err != nil {
		t.Fatal(err)
	}
	if len(emb.Vector) != 64 || emb.Tokens != 3 {
		t.Errorf("got %d dims, %d tokens", len(emb.Vector), emb.Tokens)
	}
	mu.Lock()
	if seen["model"] != "emb-model" || seen["input"] != "@group=g one two" || seen["dimensions"] != float64(64) || seenAuth != "Bearer secret" {
		t.Errorf("request body/auth: %v %q", seen, seenAuth)
	}
	mu.Unlock()
	if _, err := c.Embed(context.Background(), "emb-model", "x", 0); err != nil {
		t.Errorf("dims 0: %v", err)
	}
	mu.Lock()
	if _, has := seen["dimensions"]; has {
		t.Error("dimensions should be omitted when 0")
	}
	mu.Unlock()

	for _, tc := range []struct {
		status string
		want   int
		class  provider.Class
	}{{"429", 429, provider.RetrySame}, {"500", 500, provider.RetrySame}, {"401", 401, provider.FailoverOnly}} {
		mu.Lock()
		inject[mockprovider.HeaderStatus] = tc.status
		mu.Unlock()
		_, err := c.Embed(context.Background(), "m", "x", 8)
		var ue *provider.UpstreamError
		if !errors.As(err, &ue) || ue.Status != tc.want || provider.Classify(err) != tc.class {
			t.Errorf("status %s: got %v", tc.status, err)
		}
	}
	mu.Lock()
	delete(inject, mockprovider.HeaderStatus)
	inject[mockprovider.HeaderLatency] = "500ms"
	mu.Unlock()
	if _, err := New(srv.URL, "k", 50*time.Millisecond).Embed(context.Background(), "m", "x", 8); !errors.Is(err, provider.ErrUpstreamTimeout) {
		t.Errorf("client timeout: want ErrUpstreamTimeout, got %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if _, err := c.Embed(ctx, "m", "x", 8); !errors.Is(err, provider.ErrUpstreamTimeout) {
		t.Errorf("caller deadline: want ErrUpstreamTimeout, got %v", err)
	}

	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"object":"list","data":[]}`))
	}))
	defer bad.Close()
	if _, err := New(bad.URL, "k", time.Second).Embed(context.Background(), "m", "x", 8); !errors.Is(err, provider.ErrUpstreamMalformed) {
		t.Errorf("want ErrUpstreamMalformed, got %v", err)
	}
}
