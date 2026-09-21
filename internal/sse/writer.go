package sse

import (
	"errors"
	"fmt"
	"net/http"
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

// Send writes one "data:" event and flushes it.
func (w *Writer) Send(data string) error {
	if err := w.setDeadline(); err != nil {
		return err
	}
	if _, err := fmt.Fprintf(w.w, "data: %s\n\n", data); err != nil {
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
