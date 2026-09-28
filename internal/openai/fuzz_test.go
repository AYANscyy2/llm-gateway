package openai_test

import (
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"

	"llmgw/internal/openai"
	"llmgw/internal/provider"
)

// decodeSeeds are the request bodies the gateway, cache and provider
// tests already exercise, plus the shapes that make the two-pass decoder
// awkward: null-valued keys, a duplicate key, "stop" in both of its
// forms, and numbers JSON accepts but Go's int does not.
var decodeSeeds = []string{
	`{"model":"gpt-4o-mini","messages":[{"role":"user","content":"hi"}]}`,
	`{"model":"m","messages":[{"role":"system","content":"be brief"},{"role":"user","content":"hello"}],"max_tokens":16}`,
	`{"model":"m","messages":[],"stream":true,"stream_options":{"include_usage":true}}`,
	`{"model":"m","messages":[{"role":"user","content":"x"}],"stop":"END"}`,
	`{"model":"m","messages":[{"role":"user","content":"x"}],"stop":["a","b"]}`,
	`{"model":"m","messages":[{"role":"user","content":"x"}],"stop":null}`,
	`{"model":"m","messages":[{"role":"user","content":"x"}],"temperature":0,"top_p":1}`,
	`{"model":"m","messages":[{"role":"user","content":"x"}],"n":1}`,
	`{"model":"m","messages":[{"role":"user","content":"x"}],"n":2}`,
	`{"model":"m","messages":[{"role":"user","content":"x"}],"tools":[{"type":"function"}]}`,
	`{"model":"m","messages":[{"role":"user","content":"x"}],"logit_bias":null}`,
	`{"model":"m","messages":[{"role":"user","content":"x"}],"max_tokens":0}`,
	`{"model":"m","messages":[{"role":"user","content":"x"}],"max_tokens":99999999999999999999}`,
	`{"model":"m","messages":[{"role":"tool","content":"x"}]}`,
	`{"model":"m","messages":[{"role":"user","content":["multimodal"]}]}`,
	`{"model":"m","model":"n","messages":[{"role":"user","content":"x"}]}`,
	`{"messages":[{"role":"user","content":"x"}]}`,
	`{}`, `[]`, `null`, `"string"`, `{"model":`, ``,
}

// knownFields mirrors the decoder's own list. It is duplicated here on
// purpose: the point of the property below is to check the decoder
// against an independent statement of the contract, so sharing the list
// would make the test agree with the implementation by construction. A
// field added to ChatRequest and not here fails this target.
var knownFields = []string{
	"model", "messages", "max_tokens", "max_completion_tokens",
	"temperature", "top_p", "stop", "user", "stream", "stream_options", "n",
}

// FuzzDecodeChatRequest fuzzes the only place untrusted client bytes
// become a typed request. Two properties: it never panics, and on
// success Unsupported is exactly the set of unknown non-null top-level
// keys. That list is what makes the gateway reject a parameter instead
// of silently dropping it (DECISIONS #2), so a gap in it is a
// correctness bug, not a cosmetic one.
func FuzzDecodeChatRequest(f *testing.F) {
	for _, s := range decodeSeeds {
		f.Add([]byte(s))
	}
	f.Fuzz(func(t *testing.T, body []byte) {
		req, err := openai.DecodeChatRequest(body)
		if err != nil {
			if req != nil {
				t.Fatalf("non-nil request alongside error %v", err)
			}
			return
		}

		var raw map[string]json.RawMessage
		if err := json.Unmarshal(body, &raw); err != nil {
			t.Fatalf("decode succeeded but the body is not a JSON object: %v", err)
		}
		want := []string{}
		for k, v := range raw {
			if !slices.Contains(knownFields, k) && string(v) != "null" {
				want = append(want, k)
			}
		}
		got := slices.Clone(req.Unsupported)
		slices.Sort(got)
		slices.Sort(want)
		if len(got) == 0 {
			got = []string{}
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("Unsupported = %q, want %q (body %q)", got, want, body)
		}

		// Whatever came out must survive validation: this is the next
		// thing both the gateway and the cache call on it.
		if err := provider.ValidateRequest(req); err != nil {
			// An unsupported parameter must name a key that is really in
			// the request, or the 400 points the client at nothing.
			// Indexed params ("messages[0].role") and "messages" itself
			// are reported even when absent, by design.
			var upe *provider.UnsupportedParamError
			if errors.As(err, &upe) && !strings.Contains(upe.Param, "[") && upe.Param != "messages" {
				if _, present := raw[upe.Param]; !present {
					t.Fatalf("rejected %q which is not in the request: %q", upe.Param, body)
				}
			}
		}
	})
}
