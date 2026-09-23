package sse

import (
	"bytes"
	"io"
	"strings"
	"testing"
)

// A streaming response is parsed one event per token, so Reader.Next runs
// far more often than any per-request code. The body here is shaped like a
// real OpenAI chunk stream: a role chunk, many content deltas, [DONE].
func benchBody(chunks int) string {
	var b strings.Builder
	b.WriteString("data: {\"id\":\"chatcmpl-1\",\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\"}}]}\n\n")
	for i := range chunks {
		b.WriteString("data: {\"id\":\"chatcmpl-1\",\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\" token")
		b.WriteString(string(rune('a' + i%26)))
		b.WriteString("\"}}]}\n\n")
	}
	b.WriteString("data: [DONE]\n\n")
	return b.String()
}

func BenchmarkReaderNext(b *testing.B) {
	body := []byte(benchBody(64))
	b.SetBytes(int64(len(body)))
	b.ReportAllocs()
	for b.Loop() {
		r := NewReader(bytes.NewReader(body))
		for {
			if _, err := r.Next(); err != nil {
				if err == io.EOF {
					break
				}
				b.Fatal(err)
			}
		}
	}
}

// Multi-line data fields are the case where the reader has to join, which
// is the allocation-heavy path.
func BenchmarkReaderNextMultiline(b *testing.B) {
	body := []byte(strings.Repeat("event: message\ndata: {\"a\":1,\ndata: \"b\":2}\n\n", 64))
	b.SetBytes(int64(len(body)))
	b.ReportAllocs()
	for b.Loop() {
		r := NewReader(bytes.NewReader(body))
		for {
			if _, err := r.Next(); err != nil {
				if err == io.EOF {
					break
				}
				b.Fatal(err)
			}
		}
	}
}
