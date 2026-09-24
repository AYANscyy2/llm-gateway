package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestEvaluate(t *testing.T) {
	results := []scored{
		{pair{"a", "a'", true}, 0.97},
		{pair{"b", "b'", true}, 0.93},
		{pair{"c", "c-not", false}, 0.94},
		{pair{"d", "d-not", false}, 0.85},
	}
	got := evaluate(results, 0.90, 0.96, 0.02) // 0.90, 0.92, 0.94, 0.96
	want := []struct{ tp, fp, fn, tn int }{{2, 1, 0, 1}, {2, 1, 0, 1}, {1, 1, 1, 1}, {1, 0, 1, 2}}
	if len(got) != len(want) {
		t.Fatalf("got %d thresholds, want %d", len(got), len(want))
	}
	for i, s := range got {
		w := want[i]
		if s.TP != w.tp || s.FP != w.fp || s.FN != w.fn || s.TN != w.tn {
			t.Errorf("threshold %.2f: tp/fp/fn/tn = %d/%d/%d/%d, want %d/%d/%d/%d", s.Threshold, s.TP, s.FP, s.FN, s.TN, w.tp, w.fp, w.fn, w.tn)
		}
	}
	// At 0.96: precision 1, recall 0.5, F1 2/3.
	last := got[3]
	if last.Precision != 1 || last.Recall != 0.5 || last.F1 < 0.666 || last.F1 > 0.667 {
		t.Errorf("0.96: p=%v r=%v f1=%v", last.Precision, last.Recall, last.F1)
	}
	if len(got[2].FalseHits) != 1 || got[2].FalseHits[0].A != "c" || len(got[2].MissedHi) != 1 || got[2].MissedHi[0].A != "b" {
		t.Errorf("0.94 detail lists: %+v %+v", got[2].FalseHits, got[2].MissedHi)
	}
}

// TestDirectEmbedder covers the path used for providers whose embeddings URL
// is not base_url + /v1/embeddings: the request must go to exactly the URL
// given, carry the key, and omit "dimensions" when none was asked for, since
// providers outside OpenAI reject the unknown field.
func TestDirectEmbedder(t *testing.T) {
	var gotPath, gotAuth, gotBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		gotPath, gotAuth, gotBody = r.URL.Path, r.Header.Get("Authorization"), string(b)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"data":[{"embedding":[0.5,0.5,0.7071]}]}`)
	}))
	defer srv.Close()

	d := directEmbedder{url: srv.URL + "/v1beta/openai/embeddings", key: "k", client: srv.Client()}
	v, err := d.Embed(context.Background(), "gemini-embedding-001", "hello", 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(v) != 3 {
		t.Fatalf("vector = %v", v)
	}
	if gotPath != "/v1beta/openai/embeddings" {
		t.Errorf("path = %q; the URL must be used verbatim", gotPath)
	}
	if gotAuth != "Bearer k" {
		t.Errorf("auth = %q", gotAuth)
	}
	if strings.Contains(gotBody, "dimensions") {
		t.Errorf("body sent dimensions with -dims 0: %s", gotBody)
	}
	if !strings.Contains(gotBody, `"model":"gemini-embedding-001"`) {
		t.Errorf("body = %s", gotBody)
	}

	// dims > 0 does send the field, for providers that support it.
	if _, err := d.Embed(context.Background(), "m", "hello", 256); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(gotBody, `"dimensions":256`) {
		t.Errorf("body = %s", gotBody)
	}
}

func TestDirectEmbedderErrors(t *testing.T) {
	tests := []struct {
		name, body string
		status     int
		want       string
	}{
		{"quota", `{"error":{"message":"quota exceeded"}}`, 429, "status 429"},
		{"empty", `{"data":[]}`, 200, "no vector"},
		{"garbage", `not json`, 200, "decode"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tt.status)
				_, _ = io.WriteString(w, tt.body)
			}))
			defer srv.Close()
			d := directEmbedder{url: srv.URL, key: "k", client: srv.Client()}
			_, err := d.Embed(context.Background(), "m", "x", 0)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("err = %v, want one containing %q", err, tt.want)
			}
		})
	}
}
