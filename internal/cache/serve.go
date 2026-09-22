package cache

import (
	"crypto/rand"
	"encoding/base64"
	"strings"
	"time"
	"unicode"

	"llmgw/internal/openai"
)

// chunkBytes is the target size of one synthesized content delta. Real
// upstreams send a few tokens per chunk; a cached answer arriving as one
// blob would break clients that render incrementally.
const chunkBytes = 64

// newID makes a chatcmpl-style id: a cached answer is a new completion
// from the client's point of view and must not repeat the original's id.
func newID() string {
	var b [18]byte
	// crypto/rand.Read never returns an error on supported platforms.
	_, _ = rand.Read(b[:])
	return "chatcmpl-" + base64.RawURLEncoding.EncodeToString(b[:])
}

// Response returns the entry's response with a fresh id and created time.
func Response(e *Entry, now time.Time) *openai.ChatResponse {
	cp := *e.Response
	cp.ID = newID()
	cp.Created = now.Unix()
	cp.Choices = append([]openai.Choice(nil), e.Response.Choices...)
	return &cp
}

// Chunks synthesizes the OpenAI SSE sequence for a cached response: a
// role chunk, content chunks split on whitespace at about chunkBytes,
// the finish chunk, and, if the client asked, a trailing usage chunk.
// Every chunk shares one id and created; [DONE] is the writer's job.
func Chunks(e *Entry, includeUsage bool, now time.Time) []*openai.ChatChunk {
	id, created := newID(), now.Unix()
	mk := func(delta openai.ChunkDelta, finish *string) *openai.ChatChunk {
		return &openai.ChatChunk{
			ID: id, Object: "chat.completion.chunk", Created: created, Model: e.Response.Model,
			Choices: []openai.ChunkChoice{{Index: 0, Delta: delta, FinishReason: finish}},
		}
	}
	empty := ""
	out := []*openai.ChatChunk{mk(openai.ChunkDelta{Role: "assistant", Content: &empty}, nil)}
	content, finish := "", "stop"
	if len(e.Response.Choices) > 0 {
		content, finish = e.Response.Choices[0].Message.Content, e.Response.Choices[0].FinishReason
	}
	for _, piece := range split(content, chunkBytes) {
		p := piece
		out = append(out, mk(openai.ChunkDelta{Content: &p}, nil))
	}
	out = append(out, mk(openai.ChunkDelta{}, &finish))
	if includeUsage {
		u := e.Usage
		out = append(out, &openai.ChatChunk{
			ID: id, Object: "chat.completion.chunk", Created: created, Model: e.Response.Model,
			Choices: []openai.ChunkChoice{}, Usage: &u,
		})
	}
	return out
}

// split cuts s at the first whitespace at or after every n bytes; the
// whitespace stays with the piece before it, so no piece ever splits a
// rune or a word. Text with no whitespace is one piece.
func split(s string, n int) []string {
	var out []string
	start := 0
	for i, r := range s {
		if unicode.IsSpace(r) && i-start+1 >= n {
			out = append(out, s[start:i+1])
			start = i + 1
		}
	}
	if rest := s[start:]; rest != "" {
		out = append(out, rest)
	}
	if len(out) == 0 {
		return nil
	}
	// Merge a trailing fragment that is only whitespace into its
	// predecessor so the last delta is never blank.
	if last := out[len(out)-1]; len(out) > 1 && strings.TrimSpace(last) == "" {
		out[len(out)-2] += last
		out = out[:len(out)-1]
	}
	return out
}
