package cache

import (
	"strings"
	"testing"
	"time"

	"llmgw/internal/openai"
)

func TestResponseFreshIDAndCreated(t *testing.T) {
	e := entryFor(decode(t, base), 1, time.Now())
	now := time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC)
	a, b := Response(&e, now), Response(&e, now)
	if a.ID == e.Response.ID || a.ID == b.ID || !strings.HasPrefix(a.ID, "chatcmpl-") {
		t.Errorf("ids: original %s, got %s and %s", e.Response.ID, a.ID, b.ID)
	}
	if a.Created != now.Unix() || e.Response.Created != 1 {
		t.Errorf("created: got %d, original mutated to %d", a.Created, e.Response.Created)
	}
	if a.Choices[0].Message.Content != "four" || a.Usage != e.Usage {
		t.Errorf("content/usage not carried: %+v", a)
	}
}

func TestChunksShape(t *testing.T) {
	e := entryFor(decode(t, base), 1, time.Now())
	long := strings.Repeat("word ", 40) + "end"
	e.Response.Choices[0].Message.Content = long
	for _, includeUsage := range []bool{false, true} {
		chunks := Chunks(&e, includeUsage, time.Now())
		if len(chunks) < 4 {
			t.Fatalf("want role + several content + finish, got %d chunks", len(chunks))
		}
		first := chunks[0]
		if first.Choices[0].Delta.Role != "assistant" || first.Choices[0].Delta.Content == nil || *first.Choices[0].Delta.Content != "" {
			t.Errorf("first chunk should announce the role with empty content: %+v", first.Choices[0].Delta)
		}
		var text strings.Builder
		var finishAt int
		for i, c := range chunks {
			if c.ID != first.ID || c.Created != first.Created || c.Object != "chat.completion.chunk" || c.Model != e.Response.Model {
				t.Errorf("chunk %d envelope differs: %+v", i, c)
			}
			if len(c.Choices) > 0 {
				if c.Choices[0].Delta.Content != nil {
					text.WriteString(*c.Choices[0].Delta.Content)
				}
				if c.Choices[0].FinishReason != nil {
					finishAt = i
					if *c.Choices[0].FinishReason != "stop" {
						t.Errorf("finish_reason %q", *c.Choices[0].FinishReason)
					}
				}
			}
		}
		if text.String() != long {
			t.Errorf("reassembled text differs:\n%q\n%q", text.String(), long)
		}
		last := chunks[len(chunks)-1]
		switch {
		case includeUsage && (last.Usage == nil || *last.Usage != e.Usage || len(last.Choices) != 0):
			t.Errorf("usage chunk: %+v", last)
		case includeUsage && finishAt != len(chunks)-2:
			t.Errorf("finish chunk should precede the usage chunk (finish at %d of %d)", finishAt, len(chunks))
		case !includeUsage && (finishAt != len(chunks)-1 || last.Usage != nil):
			t.Errorf("finish chunk should be last (at %d of %d)", finishAt, len(chunks))
		}
	}
}

func TestSplit(t *testing.T) {
	cases := []struct {
		in   string
		n    int
		want []string
	}{
		{"", 4, nil},
		{"abc", 4, []string{"abc"}},
		{"abcdefgh", 4, []string{"abcdefgh"}}, // no whitespace: one piece
		{"aa bb cc dd", 4, []string{"aa bb ", "cc dd"}},
		{"héé wörld ünï", 4, []string{"héé ", "wörld ", "ünï"}},
		{"a b ", 1, []string{"a ", "b "}},
		{"tail   ", 2, []string{"tail   "}},
	}
	for _, tc := range cases {
		got := split(tc.in, tc.n)
		if strings.Join(got, "|") != strings.Join(tc.want, "|") || (got == nil) != (tc.want == nil) {
			t.Errorf("split(%q, %d) = %q, want %q", tc.in, tc.n, got, tc.want)
		}
		if strings.Join(got, "") != tc.in {
			t.Errorf("split(%q) lost text: %q", tc.in, got)
		}
	}
	_ = openai.Usage{}
}
