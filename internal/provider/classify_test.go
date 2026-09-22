package provider

import (
	"context"
	"errors"
	"fmt"
	"testing"
)

func TestClassify(t *testing.T) {
	status := func(s int) error { return &UpstreamError{Status: s, Message: "x"} }
	cases := []struct {
		name string
		err  error
		want Class
	}{
		{"nil", nil, Fatal},
		{"client cancel", context.Canceled, Fatal},
		{"wrapped client cancel", fmt.Errorf("do: %w", context.Canceled), Fatal},
		{"unsupported param", &UnsupportedParamError{Param: "tools"}, Fatal},
		{"400", status(400), Fatal},
		{"404", status(404), Fatal},
		{"413", status(413), Fatal},
		{"422", status(422), Fatal},
		{"409 other 4xx", status(409), Fatal},
		{"401", status(401), FailoverOnly},
		{"403", status(403), FailoverOnly},
		{"429", status(429), RetrySame},
		{"500", status(500), RetrySame},
		{"502", status(502), RetrySame},
		{"503", status(503), RetrySame},
		{"504", status(504), RetrySame},
		{"529 anthropic overloaded", status(529), RetrySame},
		{"501 other 5xx", status(501), FailoverOnly},
		{"wrapped upstream error", fmt.Errorf("attempt: %w", status(503)), RetrySame},
		{"timeout sentinel", fmt.Errorf("%w: x", ErrUpstreamTimeout), RetrySame},
		{"unavailable sentinel", fmt.Errorf("%w: x", ErrUpstreamUnavailable), RetrySame},
		{"malformed sentinel", fmt.Errorf("%w: x", ErrUpstreamMalformed), FailoverOnly},
		{"raw deadline", context.DeadlineExceeded, RetrySame},
		{"raw net timeout", timeoutErr{timeout: true}, RetrySame},
		{"raw net error", timeoutErr{}, RetrySame},
		{"stream error retryable", &StreamError{Type: "overloaded_error", Retryable: true}, RetrySame},
		{"stream error not retryable", &StreamError{Type: "invalid_request_error"}, FailoverOnly},
		{"unknown error", errors.New("???"), FailoverOnly},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := Classify(tc.err); got != tc.want {
				t.Fatalf("Classify(%v) = %s, want %s", tc.err, got, tc.want)
			}
		})
	}
}
