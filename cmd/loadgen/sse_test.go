package main

import (
	"io"
	"strings"
	"testing"
	"time"
)

const roleChunk = `data: {"choices":[{"delta":{"role":"assistant"},"index":0}]}`

func chunkLine(text string) string {
	return `data: {"choices":[{"delta":{"content":"` + text + `"},"index":0}]}`
}

func TestConsumeStream(t *testing.T) {
	tests := []struct {
		name        string
		body        string
		wantChunks  int
		wantContent int
		wantDone    bool
		wantErr     string
	}{
		{
			name:       "normal stream",
			body:       roleChunk + "\n\n" + chunkLine("Hello") + "\n\n" + chunkLine(" there") + "\n\ndata: [DONE]\n\n",
			wantChunks: 3, wantContent: 11, wantDone: true,
		},
		{
			name:       "usage chunk before done",
			body:       chunkLine("hi") + "\n\n" + `data: {"choices":[],"usage":{"total_tokens":3}}` + "\n\ndata: [DONE]\n\n",
			wantChunks: 2, wantContent: 2, wantDone: true,
		},
		{
			name:    "error event without done",
			body:    roleChunk + "\n\n" + `data: {"error":{"message":"upstream exploded","type":"api_error"}}` + "\n\n",
			wantErr: "stream error event",
		},
		{
			name:    "cut connection: neither done nor error",
			body:    chunkLine("par") + "\n\n",
			wantErr: "without [DONE]",
		},
		{
			name:    "malformed chunk",
			body:    "data: {not json}\n\n",
			wantErr: "malformed chunk",
		},
		{
			name:       "crlf and comments are tolerated",
			body:       ": keep-alive\r\n\r\n" + chunkLine("x") + "\r\n\r\ndata: [DONE]\r\n\r\n",
			wantChunks: 1, wantContent: 1, wantDone: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			st, err := consumeStream(strings.NewReader(tt.body), time.Now())
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("err = %v, want one containing %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if st.Chunks != tt.wantChunks {
				t.Errorf("Chunks = %d, want %d", st.Chunks, tt.wantChunks)
			}
			if st.Content != tt.wantContent {
				t.Errorf("Content = %d, want %d", st.Content, tt.wantContent)
			}
			if st.Done != tt.wantDone {
				t.Errorf("Done = %v, want %v", st.Done, tt.wantDone)
			}
		})
	}
}

// TestTTFTIgnoresRoleChunk: both providers announce the assistant role
// before any token. Counting that as the first token would report a TTFT the
// user never experienced.
func TestTTFTIgnoresRoleChunk(t *testing.T) {
	pr, pw := pipe()
	start := time.Now()
	go func() {
		pw.WriteString(roleChunk + "\n\n")
		time.Sleep(60 * time.Millisecond)
		pw.WriteString(chunkLine("first") + "\n\n")
		time.Sleep(30 * time.Millisecond)
		pw.WriteString(chunkLine("second") + "\n\ndata: [DONE]\n\n")
		pw.Close()
	}()
	st, err := consumeStream(pr, start)
	if err != nil {
		t.Fatal(err)
	}
	if st.TTFT < 60*time.Millisecond {
		t.Errorf("TTFT = %v, want >= 60ms (the role chunk must not count)", st.TTFT)
	}
	if len(st.Gaps) != 1 {
		t.Fatalf("Gaps = %v, want one inter-chunk gap", st.Gaps)
	}
	if st.Gaps[0] < 25*time.Millisecond {
		t.Errorf("gap = %v, want ~30ms", st.Gaps[0])
	}
	if st.TTLB < st.TTFT {
		t.Errorf("TTLB %v < TTFT %v", st.TTLB, st.TTFT)
	}
}

// pipe wraps io.Pipe with a string-writing end, so a test controls exactly
// when each event reaches the reader and the timings above mean something.
type pipeWriter struct{ w *io.PipeWriter }

func (p pipeWriter) WriteString(s string) { _, _ = io.WriteString(p.w, s) }
func (p pipeWriter) Close()               { _ = p.w.Close() }

func pipe() (*io.PipeReader, pipeWriter) {
	r, w := io.Pipe()
	return r, pipeWriter{w}
}
