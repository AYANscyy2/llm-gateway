package sse

import (
	"errors"
	"io"
	"net/http/httptest"
	"strings"
	"testing"
)

// readerSeeds are the inputs TestReader pins, reused so the fuzzer starts
// from shapes that are already known to be interesting rather than from
// random bytes.
var readerSeeds = []string{
	"data: hello\n\n",
	"data: a\n\ndata: b\n\n",
	"data: line1\ndata: line2\n\n",
	": keep-alive\ndata: a\n: another\n\n",
	"event: message_start\nid: 7\ndata: {}\n\n",
	"data:x\nevent:e\n\n",
	"data:  two spaces\n\n",
	"event: e\r\ndata: a\r\n\r\ndata: b\r\n\r\n",
	"data:\n\n",
	"retry: 1000\ndata: a\n\n",
	"data: a\n\ndata: b",
	"data: a\n\n\n\ndata: b\n\n",
	"",
	"data",             // field with no colon at all
	":\n\n",            // empty comment
	"\r\n\r\n",         // bare CRLF blanks
	"data: [DONE]\n\n", // the sentinel the gateway terminates on
	"event: content_block_delta\ndata: {\"delta\":{\"text\":\"hi\"}}\n\n",
}

// FuzzReaderNext drives the reader with arbitrary bytes. The reader parses
// whatever an upstream sends us, so "malformed input must not panic, must
// terminate, and must not invent bytes" is the whole contract.
func FuzzReaderNext(f *testing.F) {
	for _, s := range readerSeeds {
		for _, chunk := range []uint8{1, 7, 0} {
			f.Add([]byte(s), chunk, uint16(0))
		}
	}
	f.Fuzz(func(t *testing.T, input []byte, chunk uint8, maxLine uint16) {
		var src io.Reader = strings.NewReader(string(input))
		if chunk > 0 {
			// Split reads so events land across Read boundaries, the way
			// TCP segments deliver them.
			src = chunkedReader{src, int(chunk)}
		}
		r := NewReader(src)
		if maxLine > 0 {
			r.maxLineBytes = int(maxLine)
		}

		var total int
		// One event needs at least one byte of input, so the input length
		// plus one (a trailing event with no newline) bounds the loop.
		for i := 0; i <= len(input)+1; i++ {
			ev, err := r.Next()
			if err != nil {
				if !errors.Is(err, io.EOF) && !errors.Is(err, ErrLineTooLong) {
					t.Fatalf("Next: unexpected error kind %T: %v", err, err)
				}
				if errors.Is(err, ErrLineTooLong) && maxLine == 0 {
					t.Fatalf("line too long under the default %d-byte limit on %d bytes of input", DefaultMaxLineBytes, len(input))
				}
				if ev != (Event{}) {
					t.Fatalf("non-zero event returned with error %v: %+v", err, ev)
				}
				return
			}
			// Every byte returned came from the input, so the parser can
			// never hand back more than it was given.
			total += len(ev.Data) + len(ev.Name) + len(ev.ID)
			if total > len(input) {
				t.Fatalf("returned %d bytes from %d bytes of input", total, len(input))
			}
		}
		t.Fatalf("reader did not terminate after %d events on %d bytes", len(input)+1, len(input))
	})
}

// FuzzWriteRead pins the property the two halves of this package owe each
// other: anything Send accepts must parse back to exactly one event with
// the same data. That is what makes the gateway's stream rewriting safe --
// a chunk that survives the round trip is a chunk the client can read.
func FuzzWriteRead(f *testing.F) {
	for _, s := range []string{
		`{"a":1}`, "[DONE]", "", " ", "hello world",
		"line1\nline2", ":colon", "data: nested", "\n", "\r", "\r\n", "a\rb",
		strings.Repeat("x", 70_000),
	} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, data string) {
		rec := httptest.NewRecorder()
		w := NewWriter(rec, 0)
		if err := w.Send(data); err != nil {
			// A refusal is an acceptable answer; a corrupt stream is not.
			return
		}
		evs := readAllFuzz(t, NewReader(strings.NewReader(rec.Body.String())))
		if len(evs) != 1 {
			t.Fatalf("Send(%q) wrote %d events (%q), want exactly 1", data, len(evs), rec.Body.String())
		}
		if evs[0].Data != data {
			t.Fatalf("round trip changed the payload:\n sent %q\n got  %q\n wire %q", data, evs[0].Data, rec.Body.String())
		}
	})
}

func readAllFuzz(t *testing.T, r *Reader) []Event {
	t.Helper()
	var out []Event
	for {
		ev, err := r.Next()
		if err != nil {
			return out
		}
		out = append(out, ev)
		if len(out) > 100 {
			t.Fatal("more events than any single Send could produce")
		}
	}
}
