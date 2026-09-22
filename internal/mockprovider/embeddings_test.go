package mockprovider

import (
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestEmbedGeometry(t *testing.T) {
	const dims = 256
	c := Embed("@group=g1 what is 2+2", dims)
	if len(c) != dims || math.Abs(Cosine(c, c)-1) > 1e-6 {
		t.Fatalf("centroid should be a unit vector of %d dims: len %d", dims, len(c))
	}
	// Same group, same distance tag, different text: same similarity to
	// the centroid, deterministic across calls.
	near := Embed("@group=g1 @dist=0.04 what's two plus two", dims)
	if got := Cosine(near, c); math.Abs(got-0.96) > 1e-5 {
		t.Errorf("similarity to centroid = %.6f, want 0.96", got)
	}
	again := Embed("@group=g1 @dist=0.04 what's two plus two", dims)
	for i := range near {
		if near[i] != again[i] {
			t.Fatal("embedding is not deterministic")
		}
	}
	far := Embed("@group=g1 @dist=0.5 unrelated", dims)
	if got := Cosine(far, c); math.Abs(got-0.5) > 1e-5 {
		t.Errorf("dist 0.5 → similarity %.6f, want 0.5", got)
	}
	// Two perturbed members: ≈ product of their cosines.
	other := Embed("@group=g1 @dist=0.05 something else", dims)
	if got, want := Cosine(near, other), 0.96*0.95; math.Abs(got-want) > 0.05 {
		t.Errorf("two members: %.4f, want ≈ %.4f", got, want)
	}
	// Different groups and untagged inputs are near-orthogonal.
	for _, s := range []string{"@group=g2", "plain text with no tag", "@dist=0.01 dist without group"} {
		if got := Cosine(Embed(s, dims), c); math.Abs(got) > 0.25 {
			t.Errorf("%q vs g1 centroid: %.4f, want ≈ 0", s, got)
		}
	}
	if len(Embed("x", 0)) != 0 {
		t.Error("dims 0 should give an empty vector")
	}
}

func TestEmbeddingsEndpoint(t *testing.T) {
	srv := httptest.NewServer(New(Options{}).Handler())
	defer srv.Close()
	post := func(body string, hdrs map[string]string) (*http.Response, map[string]any) {
		req, _ := http.NewRequest(http.MethodPost, srv.URL+"/v1/embeddings", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer k")
		for k, v := range hdrs {
			req.Header.Set(k, v)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var out map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&out)
		return resp, out
	}
	resp, out := post(`{"model":"emb","input":"@group=a one two three","dimensions":8}`, nil)
	if resp.StatusCode != 200 || out["object"] != "list" {
		t.Fatalf("%d %v", resp.StatusCode, out)
	}
	data := out["data"].([]any)[0].(map[string]any)["embedding"].([]any)
	if len(data) != 8 {
		t.Errorf("dimensions not honored: %d", len(data))
	}
	if u := out["usage"].(map[string]any); u["prompt_tokens"].(float64) != 4 {
		t.Errorf("usage: %v", u)
	}
	resp, out = post(`{"model":"emb","input":["array form"]}`, nil)
	if resp.StatusCode != 200 || len(out["data"].([]any)[0].(map[string]any)["embedding"].([]any)) != defaultEmbeddingDims {
		t.Errorf("array input / default dims: %d", resp.StatusCode)
	}
	resp, _ = post(`{"model":"emb","input":["a","b"]}`, nil)
	if resp.StatusCode != 400 {
		t.Errorf("batch input should be 400, got %d", resp.StatusCode)
	}
	resp, out = post(`{"model":"emb","input":"x"}`, map[string]string{HeaderStatus: "429"})
	if resp.StatusCode != 429 || out["error"].(map[string]any)["type"] != "rate_limit_error" {
		t.Errorf("forced status: %d %v", resp.StatusCode, out)
	}
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/v1/embeddings", strings.NewReader(`{"model":"emb","input":"x"}`))
	if resp, _ := http.DefaultClient.Do(req); resp.StatusCode != 401 {
		t.Errorf("no auth: %d", resp.StatusCode)
	}
}
