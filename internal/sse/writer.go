package sse

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// Writer emits events to an HTTP response, flushing after each one.
//
// It uses http.ResponseController rather than asserting http.Flusher
// directly: the controller unwraps middleware ResponseWriter wrappers (via
// an Unwrap method) to find the real one, and also exposes per-request
// deadlines that a plain Flusher can't. With no server-wide WriteTimeout,
// SetWriteDeadline before each Send is what bounds a client that stops
// reading: a stalled write fails after writeTimeout, while a healthy stream
// of any length keeps going because the deadline moves with every event.
type Writer struct {
	w            http.ResponseWriter
	rc           *http.ResponseController
	writeTimeout time.Duration
}

// NewWriter prepares an SSE writer. writeTimeout is the maximum time a
// single event write may block; 0 disables the deadline.
func NewWriter(w http.ResponseWriter, writeTimeout time.Duration) *Writer {
	return &Writer{w: w, rc: http.NewResponseController(w), writeTimeout: writeTimeout}
}

// WriteHeader sends the SSE response headers and flushes them so the client
// sees the status immediately, before the first event exists.
func (w *Writer) WriteHeader(status int) error {
	h := w.w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache")
	h.Set("Connection", "keep-alive")
	h.Set("X-Accel-Buffering", "no") // tells nginx-style proxies not to buffer
	w.w.WriteHeader(status)
	return w.flush()
}

// ErrUnencodableData is returned by Send for a payload SSE cannot carry.
// A carriage return is a line terminator on the wire, so a reader would
// strip it and hand the peer something different from what was sent;
// there is no escape for it in the format.
var ErrUnencodableData = errors.New("sse: data contains a carriage return")

// Send writes one event and flushes it.
//
// A payload containing newlines is emitted as several "data:" lines, as
// the spec requires: the reader joins them back with "\n". Writing the
// newline raw would end the event at the first one and split a single
// chunk into several malformed events. Everything is built into one
// buffer and written once, so an event is never half on the wire.
func (w *Writer) Send(data string) error {
	if err := w.setDeadline(); err != nil {
		return err
	}
	var err error
	switch {
	case strings.ContainsRune(data, '\r'):
		return fmt.Errorf("%w (%q)", ErrUnencodableData, data)
	case !strings.ContainsRune(data, '\n'):
		// Fast path: every payload the gateway sends is JSON or [DONE].
		_, err = fmt.Fprintf(w.w, "data: %s\n\n", data)
	default:
		var b strings.Builder
		b.Grow(len(data) + 16)
		for line := range strings.SplitSeq(data, "\n") {
			b.WriteString("data: ")
			b.WriteString(line)
			b.WriteByte('\n')
		}
		b.WriteByte('\n')
		_, err = io.WriteString(w.w, b.String())
	}
	if err != nil {
		return fmt.Errorf("sse: write: %w", err)
	}
	return w.flush()
}

// Done writes the OpenAI end-of-stream sentinel.
func (w *Writer) Done() error {
	return w.Send("[DONE]")
}

func (w *Writer) setDeadline() error {
	if w.writeTimeout <= 0 {
		return nil
	}
	err := w.rc.SetWriteDeadline(time.Now().Add(w.writeTimeout))
	// httptest.ResponseRecorder and some wrappers don't support deadlines;
	// that's fine, the stream just runs without one.
	if err != nil && !errors.Is(err, http.ErrNotSupported) {
		return fmt.Errorf("sse: set write deadline: %w", err)
	}
	return nil
}

func (w *Writer) flush() error {
	if err := w.rc.Flush(); err != nil && !errors.Is(err, http.ErrNotSupported) {
		return fmt.Errorf("sse: flush: %w", err)
	}
	return nil
}
