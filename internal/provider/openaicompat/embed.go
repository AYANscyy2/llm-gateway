package openaicompat

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"

	"llmgw/internal/provider"
)

// embedRequest is the OpenAI embeddings body. dimensions is sent whenever
// the caller has one, so a config that asks for fewer dimensions than the
// model's native width gets exactly that back (text-embedding-3 supports
// it; so do the OpenAI-compatible servers that matter here).
type embedRequest struct {
	Model      string `json:"model"`
	Input      string `json:"input"`
	Dimensions int    `json:"dimensions,omitempty"`
}

type embedResponse struct {
	Object string `json:"object"`
	Data   []struct {
		Embedding []float32 `json:"embedding"`
		Index     int       `json:"index"`
	} `json:"data"`
	Usage struct {
		PromptTokens int `json:"prompt_tokens"`
		TotalTokens  int `json:"total_tokens"`
	} `json:"usage"`
}

// Embed calls POST /v1/embeddings. The caller bounds it with ctx; the
// client's request timeout applies as well, whichever is shorter.
func (c *Client) Embed(ctx context.Context, model string, input string, dims int) (provider.Embedding, error) {
	body, err := json.Marshal(embedRequest{Model: model, Input: input, Dimensions: dims})
	if err != nil {
		return provider.Embedding{}, fmt.Errorf("openaicompat: encode embedding request: %w", err)
	}
	ctx, cancel := context.WithTimeout(ctx, c.requestTimeout)
	defer cancel()
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/v1/embeddings", bytes.NewReader(body))
	if err != nil {
		return provider.Embedding{}, fmt.Errorf("openaicompat: build embedding request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Authorization", "Bearer "+c.apiKey)
	resp, err := c.http.Do(httpReq)
	if err != nil {
		return provider.Embedding{}, provider.ClassifyTransportError(err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return provider.Embedding{}, provider.ClassifyTransportError(err)
	}
	if resp.StatusCode/100 != 2 {
		return provider.Embedding{}, upstreamError(resp, raw, c.now())
	}
	var out embedResponse
	if err := json.Unmarshal(raw, &out); err != nil {
		return provider.Embedding{}, fmt.Errorf("%w: %v", provider.ErrUpstreamMalformed, err)
	}
	if len(out.Data) != 1 || len(out.Data[0].Embedding) == 0 {
		return provider.Embedding{}, fmt.Errorf("%w: embeddings response with %d vectors", provider.ErrUpstreamMalformed, len(out.Data))
	}
	return provider.Embedding{Vector: out.Data[0].Embedding, Tokens: out.Usage.PromptTokens}, nil
}
