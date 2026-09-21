// Package auth authenticates requests with gateway API keys carried as
// Bearer tokens.
package auth

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"

	"llmgw/internal/openai"
	"llmgw/internal/store"
)

// Authenticator resolves a plaintext key. store.Store satisfies it.
type Authenticator interface {
	LookupKey(ctx context.Context, plaintext string) (store.Key, error)
}

type ctxKey struct{}

// KeyFrom returns the authenticated key stored in ctx.
func KeyFrom(ctx context.Context) (store.Key, bool) {
	k, ok := ctx.Value(ctxKey{}).(store.Key)
	return k, ok
}

// WithKey returns a child context carrying k. Exported for tests of
// downstream handlers.
func WithKey(ctx context.Context, k store.Key) context.Context {
	return context.WithValue(ctx, ctxKey{}, k)
}

// Middleware requires "Authorization: Bearer <key>" on every request.
// Unknown and revoked keys get the same 401; a lookup failure (DB down)
// is a 500, because telling the client its key is invalid would be a lie.
// The plaintext key is never logged.
func Middleware(a Authenticator, logger *slog.Logger, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token, ok := bearer(r.Header.Get("Authorization"))
		if !ok {
			openai.WriteError(w, http.StatusUnauthorized, openai.ErrTypeAuthentication,
				"missing or malformed Authorization header; expected 'Bearer <api key>'", "", "invalid_api_key")
			return
		}
		key, err := a.LookupKey(r.Context(), token)
		switch {
		case errors.Is(err, store.ErrKeyNotFound):
			openai.WriteError(w, http.StatusUnauthorized, openai.ErrTypeAuthentication,
				"invalid API key", "", "invalid_api_key")
			return
		case err != nil:
			logger.ErrorContext(r.Context(), "api key lookup failed", slog.String("err", err.Error()))
			openai.WriteError(w, http.StatusInternalServerError, openai.ErrTypeAPI,
				"authentication temporarily unavailable", "", "auth_unavailable")
			return
		}
		next.ServeHTTP(w, r.WithContext(WithKey(r.Context(), key)))
	})
}

func bearer(header string) (string, bool) {
	scheme, token, ok := strings.Cut(header, " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") {
		return "", false
	}
	token = strings.TrimSpace(token)
	return token, token != ""
}
