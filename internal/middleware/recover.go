package middleware

import (
	"log/slog"
	"net/http"
	"runtime/debug"

	"llmgw/internal/openai"
)

// Recover turns a panic in a handler into a response instead of a dead
// process. Go's net/http already recovers panics per connection, but it
// does so silently: the client gets a closed connection with no body, and
// the stack goes to the server's stderr outside our structured log. This
// middleware makes the failure legible on both sides.
//
// What it does depends on whether the response is already committed:
//
//   - Nothing written yet: a 500 in the OpenAI error shape, the same
//     envelope every other error in the gateway uses. The panic value
//     never reaches the client.
//   - Already committed (a stream past its first chunk, DECISIONS #21):
//     no valid JSON can be produced any more, so the response is aborted
//     with http.ErrAbortHandler. The client sees a truncated stream, which
//     is what a dropped connection looks like anyway.
//
// Either way the panic value and stack are logged once, at Error, with the
// request_id the surrounding context carries. A panic unwinds only its own
// goroutine, so other in-flight requests are untouched.
func Recover(logger *slog.Logger, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rw := &recoverWriter{ResponseWriter: w}
		defer func() {
			v := recover()
			if v == nil {
				return
			}
			// ErrAbortHandler is the stdlib's "drop this connection
			// quietly" signal. Converting it into a 500 would contradict
			// the caller that raised it, so it passes straight through.
			if v == http.ErrAbortHandler {
				panic(v)
			}
			// debug.Stack inside a deferred call during unwinding still
			// sees the frames that panicked, so this is the real site.
			logger.ErrorContext(r.Context(), "panic in handler",
				slog.Any("panic", v),
				slog.String("method", r.Method),
				slog.String("path", r.URL.Path),
				slog.Bool("committed", rw.committed),
				slog.String("stack", string(debug.Stack())),
			)
			if rw.committed {
				panic(http.ErrAbortHandler)
			}
			openai.WriteError(w, http.StatusInternalServerError, openai.ErrTypeAPI,
				"internal server error", "", "internal_error")
		}()
		next.ServeHTTP(rw, r)
	})
}

// recoverWriter records whether anything has reached the client yet.
//
// It intercepts FlushError as well as Write and WriteHeader because
// http.ResponseController.Flush reaches the underlying writer through
// Unwrap: a handler that flushed without an explicit WriteHeader has
// still sent a 200 and its headers, and must not then be handed a JSON
// body. ResponseController looks for FlushError before http.Flusher, so
// defining it here is enough to see every flush.
type recoverWriter struct {
	http.ResponseWriter
	committed bool
}

func (w *recoverWriter) WriteHeader(code int) {
	w.committed = true
	w.ResponseWriter.WriteHeader(code)
}

func (w *recoverWriter) Write(b []byte) (int, error) {
	w.committed = true
	return w.ResponseWriter.Write(b)
}

func (w *recoverWriter) FlushError() error {
	w.committed = true
	return http.NewResponseController(w.ResponseWriter).Flush()
}

// Unwrap lets http.ResponseController reach the real writer for the
// capabilities this wrapper does not define itself (SetWriteDeadline).
func (w *recoverWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }
