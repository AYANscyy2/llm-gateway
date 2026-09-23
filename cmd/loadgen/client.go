package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"time"
)

// sample is one request's outcome, timed from the moment it was *meant* to
// be sent (see openloop.go). Every duration is measured from intended, so a
// generator that fell behind reports that as latency instead of hiding it.
type sample struct {
	intended time.Time
	lag      time.Duration // actual send minus intended
	latency  time.Duration // intended -> last byte
	service  time.Duration // actual send -> last byte
	ttft     time.Duration // streaming only
	ttlb     time.Duration
	gaps     []time.Duration
	status   int
	cache    string // x-llmgw-cache
	provider string // x-llmgw-provider
	attempts string // x-llmgw-attempts
	err      error
}

// ok reports whether the sample counts as a successful request.
func (s sample) ok() bool { return s.err == nil && s.status == http.StatusOK }

// client issues one scenario's requests. There is no http.Client.Timeout:
// on a streaming path it would cut long streams (the same reason the
// gateway forbids it upstream). Each request carries its own context
// deadline instead.
type client struct {
	hc      *http.Client
	url     string
	timeout time.Duration
}

func newClient(url string, timeout time.Duration, maxConns int) *client {
	tr := &http.Transport{
		MaxIdleConns:        maxConns,
		MaxIdleConnsPerHost: maxConns,
		MaxConnsPerHost:     0, // unlimited: the generator must never queue on the pool
		IdleConnTimeout:     90 * time.Second,
		DisableCompression:  true, // compressing a mock's fixed text would measure gzip
		ForceAttemptHTTP2:   false,
	}
	return &client{hc: &http.Client{Transport: tr}, url: url, timeout: timeout}
}

func (c *client) closeIdle() { c.hc.CloseIdleConnections() }

// chatRequest is the body the harness sends.
type chatRequest struct {
	Model         string        `json:"model"`
	Messages      []chatMessage `json:"messages"`
	MaxTokens     int           `json:"max_tokens"`
	Stream        bool          `json:"stream,omitempty"`
	StreamOptions *struct {
		IncludeUsage bool `json:"include_usage"`
	} `json:"stream_options,omitempty"`
}

type chatMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

// do issues one request and fills in the timings. intended is when the
// scheduler wanted it sent; it is already in the past when this runs.
func (c *client) do(ctx context.Context, intended time.Time, apiKey string, req chatRequest) sample {
	s := sample{intended: intended}
	body, err := json.Marshal(req)
	if err != nil {
		s.err = err
		return s
	}
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	hreq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.url+"/v1/chat/completions", bytes.NewReader(body))
	if err != nil {
		s.err = err
		return s
	}
	hreq.Header.Set("Content-Type", "application/json")
	hreq.Header.Set("Authorization", "Bearer "+apiKey)

	sent := time.Now()
	s.lag = sent.Sub(intended)
	resp, err := c.hc.Do(hreq)
	if err != nil {
		s.err = err
		s.latency, s.service = time.Since(intended), time.Since(sent)
		return s
	}
	defer resp.Body.Close()
	s.status = resp.StatusCode
	s.cache = resp.Header.Get("x-llmgw-cache")
	s.provider = resp.Header.Get("x-llmgw-provider")
	s.attempts = resp.Header.Get("x-llmgw-attempts")

	if req.Stream && resp.StatusCode == http.StatusOK {
		st, serr := consumeStream(resp.Body, intended)
		s.ttft, s.gaps, s.ttlb = st.TTFT, st.Gaps, st.TTLB
		s.err = serr
	} else {
		n, rerr := io.Copy(io.Discard, resp.Body)
		if rerr != nil {
			s.err = rerr
		} else if resp.StatusCode != http.StatusOK {
			s.err = fmt.Errorf("status %d (%d bytes)", resp.StatusCode, n)
		}
	}
	s.latency, s.service = time.Since(intended), time.Since(sent)
	return s
}
