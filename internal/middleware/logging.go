package middleware

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"time"
)

// ctxHandler wraps a slog.Handler and adds request_id from the context of
// every record. This is the only place that knows how request IDs reach
// logs; callers just use logger.InfoContext(ctx, ...).
type ctxHandler struct {
	slog.Handler
}

// NewLogHandler returns a handler that stamps request_id onto each record.
func NewLogHandler(inner slog.Handler) slog.Handler {
	return ctxHandler{Handler: inner}
}

// NewJSONHandler is the gateway's standard JSON handler: durations are
// rendered as strings ("1.2ms") instead of nanosecond integers.
func NewJSONHandler(w io.Writer) slog.Handler {
	return NewLogHandler(slog.NewJSONHandler(w, &slog.HandlerOptions{
		ReplaceAttr: func(_ []string, a slog.Attr) slog.Attr {
			if a.Value.Kind() == slog.KindDuration {
				return slog.String(a.Key, a.Value.Duration().String())
			}
			return a
		},
	}))
}

func (h ctxHandler) Handle(ctx context.Context, r slog.Record) error {
	if id := RequestIDFrom(ctx); id != "" {
		r.AddAttrs(slog.String("request_id", id))
	}
	return h.Handler.Handle(ctx, r)
}

// WithAttrs and WithGroup must re-wrap so the derived handler keeps
// injecting request_id.
func (h ctxHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return ctxHandler{Handler: h.Handler.WithAttrs(attrs)}
}

func (h ctxHandler) WithGroup(name string) slog.Handler {
	return ctxHandler{Handler: h.Handler.WithGroup(name)}
}

// statusWriter records the status code written by the handler.
type statusWriter struct {
	http.ResponseWriter
	status int
}

func (w *statusWriter) WriteHeader(code int) {
	w.status = code
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusWriter) Write(b []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	return w.ResponseWriter.Write(b)
}

// Unwrap lets http.ResponseController reach the underlying writer
// (needed for Flush in later streaming phases).
func (w *statusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// AccessLog writes one line per request with method, path, status and duration.
func AccessLog(logger *slog.Logger, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		sw := &statusWriter{ResponseWriter: w}
		// Deferred so a request that unwinds past here still gets its
		// line: Recover re-panics with http.ErrAbortHandler when a
		// committed response cannot be answered, and an aborted request
		// disappearing from the access log is exactly the case an
		// operator needs to see.
		defer func() {
			if sw.status == 0 {
				sw.status = http.StatusOK
			}
			logger.InfoContext(r.Context(), "request",
				slog.String("method", r.Method),
				slog.String("path", r.URL.Path),
				slog.Int("status", sw.status),
				slog.Duration("duration", time.Since(start)),
			)
		}()
		next.ServeHTTP(sw, r)
	})
}
