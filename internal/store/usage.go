package store

import (
	"context"
	"fmt"

	"llmgw/internal/usage"
)

// RecordUsage inserts one usage event.
func (s *Store) RecordUsage(ctx context.Context, ev usage.Event) error {
	var finish *string
	if ev.FinishReason != "" {
		finish = &ev.FinishReason
	}
	_, err := s.pool.Exec(ctx, `
		INSERT INTO usage_events (
			request_id, api_key_id, model, upstream_model, provider, stream, status, finish_reason,
			prompt_tokens, completion_tokens, usage_source, latency_ms, ttft_ms
		) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13)`,
		ev.RequestID, ev.APIKeyID, ev.Model, ev.UpstreamModel, ev.Provider, ev.Stream, string(ev.Status), finish,
		ev.PromptTokens, ev.CompletionTokens, string(ev.Source), ev.LatencyMS, ev.TTFTMS,
	)
	if err != nil {
		return fmt.Errorf("store: insert usage: %w", err)
	}
	return nil
}
