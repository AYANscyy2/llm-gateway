package provider

import (
	"context"
	"errors"
	"net"
	"net/http"
)

// Class says what the gateway may do after a failed attempt.
type Class int

const (
	// Fatal: return the error to the client now. The request itself is
	// the problem (or the client is gone), so no target can do better.
	Fatal Class = iota
	// FailoverOnly: this target won't recover by retrying (bad credential,
	// broken response), but another target may serve the request.
	FailoverOnly
	// RetrySame: transient. The same target may succeed after a backoff.
	RetrySame
)

func (c Class) String() string {
	switch c {
	case Fatal:
		return "fatal"
	case FailoverOnly:
		return "failover_only"
	case RetrySame:
		return "retry_same"
	default:
		return "unknown"
	}
}

// Classify maps an attempt's error to its Class. Typed errors are matched
// with errors.As, sentinels with errors.Is; a raw net.Error timeout is
// accepted so a transport error that escaped ClassifyTransportError still
// classifies. A nil error is Fatal only in the sense that there is
// nothing to retry; callers check err == nil first.
//
// errors.As(err, &target) walks err's %w chain and, on the first link
// whose dynamic type matches target's pointee type, copies it into target
// and returns true. That is how one switch handles wrapped and unwrapped
// errors alike without string matching.
func Classify(err error) Class {
	var unsupported *UnsupportedParamError
	var upstream *UpstreamError
	var stream *StreamError
	var netErr net.Error
	switch {
	case err == nil:
		return Fatal
	case errors.Is(err, context.Canceled):
		return Fatal
	case errors.As(err, &unsupported):
		return Fatal
	case errors.As(err, &upstream):
		return classifyStatus(upstream.Status)
	case errors.As(err, &stream):
		if stream.Retryable {
			return RetrySame
		}
		return FailoverOnly
	case errors.Is(err, ErrUpstreamTimeout), errors.Is(err, ErrUpstreamUnavailable):
		return RetrySame
	case errors.Is(err, ErrUpstreamMalformed):
		return FailoverOnly
	case errors.Is(err, context.DeadlineExceeded):
		return RetrySame
	case errors.As(err, &netErr):
		// Any raw network failure before a response is retryable; the
		// Timeout flag only changes how it is reported.
		return RetrySame
	default:
		return FailoverOnly
	}
}

// classifyStatus is the status table. Listed statuses are explicit;
// unlisted 4xx are the request's fault (Fatal), unlisted 5xx mean this
// target is unhealthy in a way a retry won't fix (FailoverOnly).
func classifyStatus(status int) Class {
	switch status {
	case http.StatusTooManyRequests, http.StatusInternalServerError, http.StatusBadGateway,
		http.StatusServiceUnavailable, http.StatusGatewayTimeout, 529:
		return RetrySame
	case http.StatusUnauthorized, http.StatusForbidden:
		return FailoverOnly
	case http.StatusBadRequest, http.StatusNotFound, http.StatusRequestEntityTooLarge, http.StatusUnprocessableEntity:
		return Fatal
	}
	if status/100 == 5 {
		return FailoverOnly
	}
	return Fatal
}
