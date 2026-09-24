package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"time"
)

// directEmbedder posts to one fixed URL instead of `base_url + /v1/embeddings`.
//
// The gateway's adapter hardcodes that suffix on purpose: config.yaml's
// `base_url` is documented as the server root, and a provider that needs a
// different path is a config error, not something to guess at request time.
// Real OpenAI-compatible endpoints do vary, though — Google's compatibility
// layer serves /v1beta/openai/embeddings — and this script is a manual
// measurement, not the request path. So the variation lives here, in the
// script, and the shipped contract stays as it is.
//
// The prompt is still built by cache.EmbeddingInput, which is the part that
// has to match the gateway (DECISIONS #30).
type directEmbedder struct {
	url    string
	key    string
	client *http.Client
}

type directRequest struct {
	Model string `json:"model"`
	Input string `json:"input"`
	// omitempty: providers outside OpenAI often reject an unknown
	// "dimensions" field outright, so -dims 0 has to send no field at all.
	Dimensions int `json:"dimensions,omitempty"`
}

type directResponse struct {
	Data []struct {
		Embedding []float32 `json:"embedding"`
	} `json:"data"`
}

func (d directEmbedder) Embed(ctx context.Context, model, input string, dims int) ([]float32, error) {
	body, err := json.Marshal(directRequest{Model: model, Input: input, Dimensions: dims})
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, d.url, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+d.key)
	resp, err := d.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode/100 != 2 {
		// The body is the useful part here: free-tier endpoints explain
		// quota and model-name problems in it.
		return nil, fmt.Errorf("embeddings %s: status %d: %s", d.url, resp.StatusCode, truncate(string(raw), 300))
	}
	var out directResponse
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("decode embeddings response: %w", err)
	}
	if len(out.Data) == 0 || len(out.Data[0].Embedding) == 0 {
		return nil, fmt.Errorf("embeddings %s: response carried no vector: %s", d.url, truncate(string(raw), 300))
	}
	return out.Data[0].Embedding, nil
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}
