// Package cache is the per-key response cache: eligibility rules, the
// canonical request form that is hashed (and, in the semantic tier,
// embedded), the lookup tiers, and the async writer and expiry janitor.
package cache

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"unicode/utf8"

	"llmgw/internal/openai"
)

// Key identifies a request to the cache. ParamsHash covers everything
// that must match exactly; RequestHash additionally covers the messages.
type Key struct {
	ParamsHash  string
	RequestHash string
}

// params is the canonical form of the fields that must match exactly for
// an entry to be served. Field order is fixed by the struct, absent values
// serialize as null, and the type of each field is what DecodeChatRequest
// produced, so two requests that differ only in JSON key order, whitespace,
// "1.0" vs "1", or "stop" as a string vs a one-element array hash equal.
//
// Not included, on purpose: stream and stream_options (a hit serves
// either), n (always 1 by the time a request gets here), user (an
// end-user identifier, not a sampling parameter; the cache is scoped by
// API key, not by end user). TestParamsHashCoverage pins this list.
type params struct {
	Model               string   `json:"model"`
	MaxTokens           *int     `json:"max_tokens"`
	MaxCompletionTokens *int     `json:"max_completion_tokens"`
	Temperature         *float64 `json:"temperature"`
	TopP                *float64 `json:"top_p"`
	Stop                []string `json:"stop"`
}

// message is the canonical form of one turn. Name is omitted when empty
// because that is what the wire type does too.
type message struct {
	Role    string `json:"role"`
	Content string `json:"content"`
	Name    string `json:"name,omitempty"`
}

type request struct {
	Params   params    `json:"params"`
	Messages []message `json:"messages"`
}

// KeyFor computes the cache key for a decoded request.
func KeyFor(req *openai.ChatRequest) Key {
	p := paramsOf(req)
	return Key{
		ParamsHash:  hash(marshal(p)),
		RequestHash: hash(marshal(request{Params: p, Messages: messagesOf(req)})),
	}
}

// EmbeddingInput is the text the semantic tier embeds: the canonical
// serialization of the whole message list, system prompt included.
// Embedding only the last user turn would make "and what about Paris?"
// hit across unrelated conversations.
func EmbeddingInput(req *openai.ChatRequest) string {
	return string(marshal(messagesOf(req)))
}

// InputChars counts the characters (runes) the semantic tier would embed.
func InputChars(req *openai.ChatRequest) int {
	return utf8.RuneCountInString(EmbeddingInput(req))
}

func paramsOf(req *openai.ChatRequest) params {
	p := params{
		Model: req.Model, MaxTokens: req.MaxTokens, MaxCompletionTokens: req.MaxCompletionTokens,
		Temperature: req.Temperature, TopP: req.TopP,
	}
	// "stop": [] and an absent stop mean the same thing.
	if len(req.Stop) > 0 {
		p.Stop = []string(req.Stop)
	}
	return p
}

func messagesOf(req *openai.ChatRequest) []message {
	out := make([]message, len(req.Messages))
	for i, m := range req.Messages {
		out[i] = message{Role: m.Role, Content: m.Content, Name: m.Name}
	}
	return out
}

// marshal is encoding/json without HTML escaping: the output is hashed
// and embedded, never sent to a browser, and "<" should embed as "<".
// encoding/json is deterministic for these inputs: struct fields in
// declaration order, no maps involved, floats in the shortest
// round-trippable form.
func marshal(v any) []byte {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	// Only the canonical structs above are encoded here; they cannot fail.
	_ = enc.Encode(v)
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n"))
}

func hash(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}
