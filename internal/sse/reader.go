// Package sse implements the Server-Sent Events wire format in both
// directions, independent of any provider's event vocabulary.
package sse

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"strings"
)

// Event is one parsed SSE event. Data has multi-line "data:" fields joined
// with "\n", per the spec.
type Event struct {
	Name string // "event:" field; empty if absent
	Data string
	ID   string
}

// DefaultMaxLineBytes bounds a single line. It only guards against a
// misbehaving upstream; real events are a few KB.
const DefaultMaxLineBytes = 16 << 20

// ErrLineTooLong is returned when a line exceeds the reader's limit.
var ErrLineTooLong = errors.New("sse: line exceeds limit")

// Reader parses events from a stream. Unlike bufio.Scanner it has no
// fixed token size: lines are accumulated with ReadSlice until a newline
// arrives, so a 200KB data line is handled, and a line beyond MaxLineBytes
// is an explicit error rather than a silent stop.
type Reader struct {
	br           *bufio.Reader
	maxLineBytes int
}

// NewReader wraps r. Reads block on r, so cancellation is the caller's job
// via whatever r is (typically an http.Response.Body tied to a context).
func NewReader(r io.Reader) *Reader {
	return &Reader{br: bufio.NewReader(r), maxLineBytes: DefaultMaxLineBytes}
}

// Next returns the next event. At end of stream it returns io.EOF; a
// partial event pending at EOF is returned first, then EOF on the
// following call.
func (r *Reader) Next() (Event, error) {
	var ev Event
	var data []string
	seen := false // any field seen since the last dispatch

	for {
		line, err := r.readLine()
		if err != nil {
			if errors.Is(err, io.EOF) && seen {
				ev.Data = strings.Join(data, "\n")
				return ev, nil
			}
			return Event{}, err
		}
		if len(line) == 0 {
			if !seen {
				continue // stray blank line, nothing to dispatch
			}
			ev.Data = strings.Join(data, "\n")
			return ev, nil
		}
		if line[0] == ':' {
			continue // comment (keep-alive)
		}
		field, value, _ := bytes.Cut(line, []byte{':'})
		// Spec: a single leading space after the colon is not part of the value.
		value = bytes.TrimPrefix(value, []byte{' '})
		switch string(field) {
		case "data":
			data = append(data, string(value))
			seen = true
		case "event":
			ev.Name = string(value)
			seen = true
		case "id":
			ev.ID = string(value)
			seen = true
		default:
			// "retry" and unknown fields are ignored but still count as
			// part of an event for dispatch purposes.
			seen = true
		}
	}
}

// readLine returns one line without its trailing \n or \r\n, handling
// lines longer than the bufio buffer.
func (r *Reader) readLine() ([]byte, error) {
	var full []byte
	for {
		chunk, err := r.br.ReadSlice('\n')
		full = append(full, chunk...)
		if len(full) > r.maxLineBytes {
			return nil, fmt.Errorf("%w (%d bytes)", ErrLineTooLong, r.maxLineBytes)
		}
		if err == nil {
			break
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		if errors.Is(err, io.EOF) && len(full) > 0 {
			break // final line without newline
		}
		return nil, err
	}
	full = bytes.TrimSuffix(full, []byte{'\n'})
	full = bytes.TrimSuffix(full, []byte{'\r'})
	return full, nil
}
