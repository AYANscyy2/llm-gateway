package store

import (
	"context"
	"encoding/json"
	"fmt"

	"llmgw/internal/usage"
)

// RecordUsage inserts one usage event.
func (s *Store) RecordUsage(ctx context.Context, ev usage.Event) error {
	var finish *string
	if ev.FinishReason != "" {
		finish = &ev.FinishReason
	}
	// pgx encodes a []byte as bytea, not jsonb; a nil interface becomes
	// SQL NULL and a string is cast by the column type.
	var log any
	if len(ev.Attempts) > 0 {
		b, err := json.Marshal(ev.Attempts)
		if err != nil {
			return fmt.Errorf("store: encode attempts: %w", err)
		}
		log = string(b)
	}
	var cacheResult *string
	if ev.CacheResult != "" {
		cacheResult = &ev.CacheResult
	}
	_, err := s.pool.Exec(ctx, `
		INSERT INTO usage_events (
			request_id, api_key_id, model, upstream_model, provider, stream, status, finish_reason,
			prompt_tokens, completion_tokens, usage_source, latency_ms, ttft_ms, attempts, attempt_log,
			cache_result, cache_similarity, cost_nanousd, saved_cost_nanousd, embedding_tokens, embedding_cost_nanousd
		) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18, $19, $20, $21)`,
		ev.RequestID, ev.APIKeyID, ev.Model, ev.UpstreamModel, ev.Provider, ev.Stream, string(ev.Status), finish,
		ev.PromptTokens, ev.CompletionTokens, string(ev.Source), ev.LatencyMS, ev.TTFTMS, len(ev.Attempts), log,
		cacheResult, ev.CacheSimilarity, ev.CostNanoUSD, ev.SavedCostNanoUSD, ev.EmbeddingTokens, ev.EmbeddingCostNanoUSD,
	)
	if err != nil {
		return fmt.Errorf("store: insert usage: %w", err)
	}
	return nil
}
