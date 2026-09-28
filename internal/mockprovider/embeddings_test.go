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
	// Decoded into a typed shape rather than map[string]any: the wire
	// contract is what this test is about, and a missing field should
	// read as a zero value in a comparison, not as a panic in a cast.
	type embeddingsResponse struct {
		Object string `json:"object"`
		Data   []struct {
			Embedding []float64 `json:"embedding"`
			Index     int       `json:"index"`
		} `json:"data"`
		Usage struct {
			PromptTokens int `json:"prompt_tokens"`
		} `json:"usage"`
		Error struct {
			Type string `json:"type"`
		} `json:"error"`
	}
	post := func(body string, hdrs map[string]string) (*http.Response, embeddingsResponse) {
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
		var out embeddingsResponse
		_ = json.NewDecoder(resp.Body).Decode(&out)
		return resp, out
	}
	resp, out := post(`{"model":"emb","input":"@group=a one two three","dimensions":8}`, nil)
	if resp.StatusCode != 200 || out.Object != "list" {
		t.Fatalf("%d %+v", resp.StatusCode, out)
	}
	if len(out.Data) != 1 || len(out.Data[0].Embedding) != 8 {
		t.Errorf("dimensions not honored: %+v", out.Data)
	}
	if out.Usage.PromptTokens != 4 {
		t.Errorf("usage: %+v", out.Usage)
	}
	resp, out = post(`{"model":"emb","input":["array form"]}`, nil)
	if resp.StatusCode != 200 || len(out.Data) != 1 || len(out.Data[0].Embedding) != defaultEmbeddingDims {
		t.Errorf("array input / default dims: %d %+v", resp.StatusCode, out.Data)
	}
	resp, _ = post(`{"model":"emb","input":["a","b"]}`, nil)
	if resp.StatusCode != 400 {
		t.Errorf("batch input should be 400, got %d", resp.StatusCode)
	}
	resp, out = post(`{"model":"emb","input":"x"}`, map[string]string{HeaderStatus: "429"})
	if resp.StatusCode != 429 || out.Error.Type != "rate_limit_error" {
		t.Errorf("forced status: %d %+v", resp.StatusCode, out)
	}
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/v1/embeddings", strings.NewReader(`{"model":"emb","input":"x"}`))
	if resp, _ := http.DefaultClient.Do(req); resp.StatusCode != 401 {
		t.Errorf("no auth: %d", resp.StatusCode)
	}
}
