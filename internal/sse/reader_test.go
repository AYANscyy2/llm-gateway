package sse

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"testing"
)

// chunkedReader returns at most n bytes per Read so events land split
// across reads, like real TCP segments.
type chunkedReader struct {
	r io.Reader
	n int
}

func (c chunkedReader) Read(p []byte) (int, error) {
	if len(p) > c.n {
		p = p[:c.n]
	}
	return c.r.Read(p)
}

func readAll(t *testing.T, r *Reader) []Event {
	t.Helper()
	var out []Event
	for {
		ev, err := r.Next()
		if errors.Is(err, io.EOF) {
			return out
		}
		if err != nil {
			t.Fatalf("Next: %v", err)
		}
		out = append(out, ev)
	}
}

func TestReader(t *testing.T) {
	long := strings.Repeat("x", 200_000)
	cases := []struct {
		name  string
		input string
		want  []Event
	}{
		{"single", "data: hello\n\n", []Event{{Data: "hello"}}},
		{"two events", "data: a\n\ndata: b\n\n", []Event{{Data: "a"}, {Data: "b"}}},
		{"multi-line data joined", "data: line1\ndata: line2\n\n", []Event{{Data: "line1\nline2"}}},
		{"comments skipped", ": keep-alive\ndata: a\n: another\n\n", []Event{{Data: "a"}}},
		{"comment-only block dispatches nothing", ": ping\n\ndata: a\n\n", []Event{{Data: "a"}}},
		{"event and id fields", "event: message_start\nid: 7\ndata: {}\n\n", []Event{{Name: "message_start", ID: "7", Data: "{}"}}},
		{"no space after colon", "data:x\nevent:e\n\n", []Event{{Name: "e", Data: "x"}}},
		{"only first space stripped", "data:  two spaces\n\n", []Event{{Data: " two spaces"}}},
		{"crlf", "event: e\r\ndata: a\r\n\r\ndata: b\r\n\r\n", []Event{{Name: "e", Data: "a"}, {Data: "b"}}},
		{"empty data field", "data:\n\n", []Event{{Data: ""}}},
		{"retry ignored", "retry: 1000\ndata: a\n\n", []Event{{Data: "a"}}},
		{"long line", "data: " + long + "\n\n", []Event{{Data: long}}},
		{"trailing event without blank line", "data: a\n\ndata: b", []Event{{Data: "a"}, {Data: "b"}}},
		{"trailing event without final newline", "data: a\n\ndata: b\n", []Event{{Data: "a"}, {Data: "b"}}},
		{"multiple blank lines between", "data: a\n\n\n\ndata: b\n\n", []Event{{Data: "a"}, {Data: "b"}}},
		{"empty", "", nil},
		{"anthropic-shaped", "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"delta\":{\"text\":\"hi\"}}\n\nevent: ping\ndata: {\"type\": \"ping\"}\n\n",
			[]Event{{Name: "content_block_delta", Data: `{"type":"content_block_delta","delta":{"text":"hi"}}`}, {Name: "ping", Data: `{"type": "ping"}`}}},
	}
	for _, tc := range cases {
		for _, size := range []int{1, 7, 4096, 1 << 20} {
			t.Run(tc.name+"/read="+itoa(size), func(t *testing.T) {
				got := readAll(t, NewReader(chunkedReader{strings.NewReader(tc.input), size}))
				if !reflect.DeepEqual(got, tc.want) {
					t.Fatalf("got  %+v\nwant %+v", got, tc.want)
				}
			})
		}
	}
}

func TestReaderLineTooLong(t *testing.T) {
	r := NewReader(strings.NewReader("data: " + strings.Repeat("y", 100) + "\n\n"))
	r.maxLineBytes = 50
	_, err := r.Next()
	if !errors.Is(err, ErrLineTooLong) {
		t.Fatalf("err = %v, want ErrLineTooLong", err)
	}
}

func TestWriter(t *testing.T) {
	rec := httptest.NewRecorder()
	w := NewWriter(rec, 0)
	if err := w.WriteHeader(http.StatusOK); err != nil {
		t.Fatal(err)
	}
	if err := w.Send(`{"a":1}`); err != nil {
		t.Fatal(err)
	}
	if err := w.Done(); err != nil {
		t.Fatal(err)
	}
	for k, v := range map[string]string{
		"Content-Type": "text/event-stream", "Cache-Control": "no-cache", "X-Accel-Buffering": "no",
	} {
		if got := rec.Header().Get(k); got != v {
			t.Errorf("%s = %q, want %q", k, got, v)
		}
	}
	if !rec.Flushed {
		t.Error("not flushed")
	}
	if got, want := rec.Body.String(), "data: {\"a\":1}\n\ndata: [DONE]\n\n"; got != want {
		t.Errorf("body = %q, want %q", got, want)
	}
	// Round-trip through our own reader.
	evs := readAll(t, NewReader(strings.NewReader(rec.Body.String())))
	if len(evs) != 2 || evs[0].Data != `{"a":1}` || evs[1].Data != "[DONE]" {
		t.Errorf("round trip = %+v", evs)
	}
}

func itoa(n int) string { return strconv.Itoa(n) }

// TestWriterMultiLineData pins the encoding a fuzzed round trip found
// missing: a payload with a newline in it must come out the other side
// as one event with the newline intact, not as two truncated events.
func TestWriterMultiLineData(t *testing.T) {
	cases := []struct {
		name    string
		data    string
		want    string // wire bytes
		wantErr bool
	}{
		{"single line unchanged", `{"a":1}`, "data: {\"a\":1}\n\n", false},
		{"empty", "", "data: \n\n", false},
		{"two lines", "line1\nline2", "data: line1\ndata: line2\n\n", false},
		{"trailing newline", "a\n", "data: a\ndata: \n\n", false},
		{"leading newline", "\na", "data: \ndata: a\n\n", false},
		{"blank line inside", "a\n\nb", "data: a\ndata: \ndata: b\n\n", false},
		{"carriage return rejected", "a\rb", "", true},
		{"crlf rejected", "a\r\nb", "", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			err := NewWriter(rec, 0).Send(tc.data)
			if tc.wantErr {
				if !errors.Is(err, ErrUnencodableData) {
					t.Fatalf("err = %v, want ErrUnencodableData", err)
				}
				if rec.Body.Len() != 0 {
					t.Errorf("rejected payload still wrote %q", rec.Body.String())
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got := rec.Body.String(); got != tc.want {
				t.Fatalf("wire = %q, want %q", got, tc.want)
			}
			evs := readAll(t, NewReader(strings.NewReader(rec.Body.String())))
			if len(evs) != 1 || evs[0].Data != tc.data {
				t.Fatalf("round trip = %+v, want one event with %q", evs, tc.data)
			}
		})
	}
}
