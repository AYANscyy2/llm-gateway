package gateway_test

import (
	"context"
	"testing"
	"time"

	"llmgw/internal/mockprovider"
	"llmgw/internal/testutil"
	"llmgw/internal/usage"
)

const chainStreamReq = `{"model":"gpt-chain","stream":true,"messages":[{"role":"user","content":"hi there"}]}`

// roleChunks counts chunks that only announce the assistant role.
func roleChunks(s streamed) int {
	n := 0
	for _, c := range s.chunks {
		if len(c.Choices) > 0 && c.Choices[0].Delta.Role != "" {
			n++
		}
	}
	return n
}

func TestStreamFailoverBeforeFirstToken(t *testing.T) {
	testutil.NoLeaks(t)
	ch := newChainHarness(t, "")
	ch.setMock(step(mockprovider.HeaderOutputTokens, "3"))
	// Primary sends its role chunk, then an error event before any token,
	// twice (the error is retryable, so the first one is retried on the
	// same target). Nothing has reached the client yet, so the fallback
	// serves the whole stream and the client sees one clean stream.
	failEarly := step(mockprovider.HeaderFailAfter, "0", mockprovider.HeaderOutputTokens, "3")
	ch.m.Script("gpt-mini", failEarly, failEarly)

	got := consume(context.Background(), t, ch.gw.Client(), ch.gw.URL, chainStreamReq, 0, nil)
	if got.resp.StatusCode != 200 || got.err != nil || !got.done() || got.errorEvent() != nil {
		t.Fatalf("status %d err %v done %t errorEvent %v", got.resp.StatusCode, got.err, got.done(), got.errorEvent())
	}
	wantAttemptHeaders(t, got.resp.Header, "mock", "3")
	if roleChunks(got) != 1 || got.text() != "tok0 tok1 tok2" {
		t.Errorf("role chunks %d text %q; want exactly one role chunk and the fallback's text", roleChunks(got), got.text())
	}
	for i, c := range got.chunks {
		if c.Model != "claude-mock" {
			t.Errorf("chunk %d model = %q, want claude-mock (cross_model fallback)", i, c.Model)
		}
	}
	if ch.m.Calls("gpt-mini") != 2 || ch.m.Calls("claude-mock") != 1 {
		t.Errorf("calls: gpt-mini %d claude-mock %d", ch.m.Calls("gpt-mini"), ch.m.Calls("claude-mock"))
	}
	ev := ch.rec.last(t)
	if ev.Status != usage.StatusCompleted || ev.Provider != "mock" || outcomes(ev) != "oai:stream_error oai:stream_error mock:ok" || ev.Source != usage.SourceProvider {
		t.Errorf("usage row = %+v", ev)
	}
}

func TestStreamNoRetryAfterFirstToken(t *testing.T) {
	testutil.NoLeaks(t)
	ch := newChainHarness(t, "")
	// One token reaches the client, then the upstream fails: the commit
	// point has passed, so the failure is reported in-band and nothing is
	// retried, even though a healthy fallback exists.
	ch.m.Script("gpt-mini", step(mockprovider.HeaderFailAfter, "1", mockprovider.HeaderOutputTokens, "3"))

	got := consume(context.Background(), t, ch.gw.Client(), ch.gw.URL, chainStreamReq, 0, nil)
	if got.resp.StatusCode != 200 || got.done() {
		t.Fatalf("status %d done %t", got.resp.StatusCode, got.done())
	}
	wantAttemptHeaders(t, got.resp.Header, "oai", "1")
	if got.text() != "tok0" {
		t.Errorf("text = %q", got.text())
	}
	if e := got.errorEvent(); e == nil || e.Type != "api_error" {
		t.Fatalf("error event = %+v", e)
	}
	if ch.m.Calls("gpt-mini") != 1 || ch.m.Calls("claude-mock") != 0 {
		t.Errorf("calls: gpt-mini %d claude-mock %d; want exactly one upstream call", ch.m.Calls("gpt-mini"), ch.m.Calls("claude-mock"))
	}
	ev := ch.rec.last(t)
	if ev.Status != usage.StatusError || len(ev.Attempts) != 1 || ev.Attempts[0].Outcome != "ok" {
		t.Errorf("usage row = %+v", ev)
	}
}

func TestStreamFailoverOnStatus(t *testing.T) {
	testutil.NoLeaks(t)
	ch := newChainHarness(t, "")
	ch.m.Script("gpt-mini", step(mockprovider.HeaderStatus, "503"), step(mockprovider.HeaderStatus, "503"))
	got := consume(context.Background(), t, ch.gw.Client(), ch.gw.URL, chainStreamReq, 0, nil)
	if got.resp.StatusCode != 200 || !got.done() {
		t.Fatalf("status %d done %t", got.resp.StatusCode, got.done())
	}
	wantAttemptHeaders(t, got.resp.Header, "mock", "3")
	if roleChunks(got) != 1 {
		t.Errorf("role chunks = %d", roleChunks(got))
	}
	if d := ch.sleep.slept(); len(d) != 1 {
		t.Errorf("sleeps = %v", d)
	}
}

func TestStreamFailoverOnIdleBeforeFirstToken(t *testing.T) {
	testutil.NoLeaks(t)
	ch := newChainHarnessTimeout(t, "", 150*time.Millisecond)
	// Headers and the role chunk arrive at once, then the primary stalls
	// past the idle limit before its first token.
	ch.m.Script("gpt-mini", step(mockprovider.HeaderTTFT, "5s"))
	got := consume(context.Background(), t, ch.gw.Client(), ch.gw.URL, chainStreamReq, 0, nil)
	if got.resp.StatusCode != 200 || !got.done() {
		t.Fatalf("status %d done %t err %v", got.resp.StatusCode, got.done(), got.err)
	}
	wantAttemptHeaders(t, got.resp.Header, "oai", "2")
	if got := outcomes(ch.rec.last(t)); got != "oai:timeout oai:ok" {
		t.Errorf("attempts = %s", got)
	}
}

func TestStreamDropAfterHeadersIsRetried(t *testing.T) {
	testutil.NoLeaks(t)
	ch := newChainHarness(t, "")
	// 200, then the connection is cut with no events: a transport fault
	// before any content, retried on the same target.
	ch.m.Script("gpt-mini", step(mockprovider.HeaderDrop, mockprovider.DropAfterHeaders))
	got := consume(context.Background(), t, ch.gw.Client(), ch.gw.URL, chainStreamReq, 0, nil)
	if got.resp.StatusCode != 200 || !got.done() {
		t.Fatalf("status %d done %t", got.resp.StatusCode, got.done())
	}
	wantAttemptHeaders(t, got.resp.Header, "oai", "2")
	if got := outcomes(ch.rec.last(t)); got != "oai:unavailable oai:ok" {
		t.Errorf("attempts = %s", got)
	}
}

func TestStreamEmptyBodyIsFailoverOnly(t *testing.T) {
	testutil.NoLeaks(t)
	// A clean 200 with a well-formed, empty SSE body: the target is
	// broken, not busy. With no fallback that is a single attempt.
	raw := newRawMock(t, "")
	gw := newGatewayFor(t, raw.URL, time.Second)
	got := consume(context.Background(), t, gw.Client(), gw.URL, streamReq, 0, nil)
	if got.resp.StatusCode != 502 {
		t.Fatalf("status %d", got.resp.StatusCode)
	}
	wantAttemptHeaders(t, got.resp.Header, "mock", "1")
}
