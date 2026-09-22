package cache

import (
	"strings"
	"testing"

	"llmgw/internal/openai"
	"llmgw/internal/usage"
)

func TestEligible(t *testing.T) {
	f := func(v float64) *float64 { return &v }
	on := Policy{Enabled: true}
	cases := []struct {
		name   string
		in     LookupInput
		reason string
	}{
		{"disabled route", LookupInput{Req: decode(t, base), Policy: Policy{}, MaxInputChars: 100}, ReasonDisabled},
		{"bypass header", LookupInput{Req: decode(t, base), Policy: on, Header: "bypass", MaxInputChars: 100}, ReasonHeader},
		{"other header value is ignored", LookupInput{Req: decode(t, base), Policy: on, Header: "please", MaxInputChars: 100}, ""},
		{"temperature 0", LookupInput{Req: decode(t, base), Policy: on, MaxInputChars: 100}, ""},
		{"temperature absent", LookupInput{Req: decode(t, strings.Replace(base, `"temperature":0,`, "", 1)), Policy: on, MaxInputChars: 100}, ""},
		{"temperature 0.7", LookupInput{Req: withTemp(t, f(0.7)), Policy: on, MaxInputChars: 100}, ReasonTemperature},
		{"temperature 0.7 with opt-in", LookupInput{Req: withTemp(t, f(0.7)), Policy: Policy{Enabled: true, AllowNonzeroTemperature: true}, MaxInputChars: 100}, ""},
		{"oversized", LookupInput{Req: decode(t, base), Policy: on, MaxInputChars: 10}, ReasonOversized},
		{"exactly at the limit", LookupInput{Req: decode(t, base), Policy: on, MaxInputChars: InputChars(decode(t, base))}, ""},
		{"unsupported field", LookupInput{Req: decode(t, strings.Replace(base, `"model":"m"`, `"model":"m","tools":[]`, 1)), Policy: on, MaxInputChars: 100}, ReasonInvalid},
		{"n=2", LookupInput{Req: decode(t, strings.Replace(base, `"model":"m"`, `"model":"m","n":2`, 1)), Policy: on, MaxInputChars: 100}, ReasonInvalid},
		{"tool role", LookupInput{Req: decode(t, strings.Replace(base, `"role":"user"`, `"role":"tool"`, 1)), Policy: on, MaxInputChars: 100}, ReasonInvalid},
		{"disabled wins over header", LookupInput{Req: decode(t, base), Header: "bypass", MaxInputChars: 100}, ReasonDisabled},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := Eligible(tc.in); got != tc.reason {
				t.Errorf("Eligible = %q, want %q", got, tc.reason)
			}
		})
	}
}

func withTemp(t *testing.T, temp *float64) *openai.ChatRequest {
	t.Helper()
	req := decode(t, base)
	req.Temperature = temp
	return req
}

func TestWritable(t *testing.T) {
	ok := Outcome{Status: usage.StatusCompleted, FinishReason: "stop", Source: usage.SourceProvider, Content: "4"}
	mod := func(f func(*Outcome)) Outcome { o := ok; f(&o); return o }
	cases := []struct {
		name   string
		o      Outcome
		reason string
	}{
		{"complete stop", ok, ""},
		{"cross-model target", mod(func(o *Outcome) { o.CrossModel = true }), ReasonCrossModel},
		{"cancelled", mod(func(o *Outcome) { o.Status = usage.StatusCancelled }), ReasonIncomplete},
		{"error", mod(func(o *Outcome) { o.Status = usage.StatusError }), ReasonIncomplete},
		{"finish length", mod(func(o *Outcome) { o.FinishReason = "length" }), ReasonFinishReason},
		{"finish content_filter", mod(func(o *Outcome) { o.FinishReason = "content_filter" }), ReasonFinishReason},
		{"finish empty", mod(func(o *Outcome) { o.FinishReason = "" }), ReasonFinishReason},
		{"estimated usage", mod(func(o *Outcome) { o.Source = usage.SourceEstimated }), ReasonPartialUsage},
		{"empty content", mod(func(o *Outcome) { o.Content = "" }), ReasonEmpty},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := Writable(tc.o); got != tc.reason {
				t.Errorf("Writable = %q, want %q", got, tc.reason)
			}
		})
	}
}
