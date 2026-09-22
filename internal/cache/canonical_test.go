package cache

import (
	"reflect"
	"strings"
	"testing"

	"llmgw/internal/openai"
)

func decode(t *testing.T, body string) *openai.ChatRequest {
	t.Helper()
	req, err := openai.DecodeChatRequest([]byte(body))
	if err != nil {
		t.Fatalf("decode %s: %v", body, err)
	}
	return req
}

const base = `{"model":"m","messages":[{"role":"system","content":"be brief"},{"role":"user","content":"hi <there>"}],"temperature":0,"max_tokens":10,"stop":"END"}`

func TestCanonicalDeterminism(t *testing.T) {
	ref := KeyFor(decode(t, base))
	cases := []struct {
		name string
		body string
		same bool // same RequestHash as base
	}{
		{"key order", `{"stop":"END","max_tokens":10,"temperature":0,"messages":[{"role":"system","content":"be brief"},{"role":"user","content":"hi <there>"}],"model":"m"}`, true},
		{"whitespace", "{ \"model\" : \"m\",\n \"messages\": [ {\"role\":\"system\",\"content\":\"be brief\"} , {\"role\":\"user\",\"content\":\"hi <there>\"} ],\n\"temperature\": 0.0, \"max_tokens\": 10, \"stop\": \"END\" }", true},
		{"stop as one-element array", strings.Replace(base, `"stop":"END"`, `"stop":["END"]`, 1), true},
		{"message name absent vs empty", strings.Replace(base, `"role":"user"`, `"role":"user","name":""`, 1), true},
		{"stream is not hashed", strings.Replace(base, `"model":"m"`, `"model":"m","stream":true,"stream_options":{"include_usage":true}`, 1), true},
		{"user is not hashed", strings.Replace(base, `"model":"m"`, `"model":"m","user":"u1"`, 1), true},
		{"n is not hashed", strings.Replace(base, `"model":"m"`, `"model":"m","n":1`, 1), true},
		{"empty stop array equals absent", strings.Replace(strings.Replace(base, `"stop":"END"`, `"stop":[]`, 1), `,"stop":[]`, "", 1), false},
		{"content whitespace matters", strings.Replace(base, `hi <there>`, `hi <there> `, 1), false},
		{"temperature absent differs from 0", strings.Replace(base, `"temperature":0,`, "", 1), false},
		{"different model", strings.Replace(base, `"model":"m"`, `"model":"m2"`, 1), false},
		{"different max_tokens", strings.Replace(base, `"max_tokens":10`, `"max_tokens":11`, 1), false},
		{"max_completion_tokens instead", strings.Replace(base, `"max_tokens":10`, `"max_completion_tokens":10`, 1), false},
		{"top_p set", strings.Replace(base, `"max_tokens":10`, `"max_tokens":10,"top_p":0.9`, 1), false},
		{"different stop", strings.Replace(base, `"stop":"END"`, `"stop":"STOP"`, 1), false},
		{"message name set", strings.Replace(base, `"role":"user"`, `"role":"user","name":"bob"`, 1), false},
		{"role differs", strings.Replace(base, `"role":"system"`, `"role":"user"`, 1), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := KeyFor(decode(t, tc.body))
			if (got.RequestHash == ref.RequestHash) != tc.same {
				t.Errorf("RequestHash equal = %v, want %v", !tc.same, tc.same)
			}
			if len(got.RequestHash) != 64 || len(got.ParamsHash) != 64 {
				t.Errorf("hashes should be sha256 hex: %+v", got)
			}
		})
	}
	// The special case: "stop": [] and no stop must hash equal to each other.
	a := KeyFor(decode(t, strings.Replace(base, `"stop":"END"`, `"stop":[]`, 1)))
	b := KeyFor(decode(t, strings.Replace(base, `,"stop":"END"`, ``, 1)))
	if a != b {
		t.Error(`"stop": [] and absent stop should hash equal`)
	}
}

func TestParamsHashSeparatesMessages(t *testing.T) {
	a := KeyFor(decode(t, base))
	b := KeyFor(decode(t, strings.Replace(base, `hi <there>`, `hello`, 1)))
	if a.ParamsHash != b.ParamsHash {
		t.Error("different messages, same params: ParamsHash should match")
	}
	if a.RequestHash == b.RequestHash {
		t.Error("different messages: RequestHash should differ")
	}
}

// TestParamsHashCoverage pins the decision about every ChatRequest field:
// hashed, or deliberately not. Adding a field (tools, response_format,
// ...) fails this test until the author picks a side.
func TestParamsHashCoverage(t *testing.T) {
	hashed := map[string]bool{"Model": true, "MaxTokens": true, "MaxCompletionTokens": true, "Temperature": true, "TopP": true, "Stop": true, "Messages": true}
	notHashed := map[string]bool{"Stream": true, "StreamOptions": true, "N": true, "User": true, "Unsupported": true}
	rt := reflect.TypeFor[openai.ChatRequest]()
	for i := 0; i < rt.NumField(); i++ {
		name := rt.Field(i).Name
		if !hashed[name] && !notHashed[name] {
			t.Errorf("ChatRequest.%s is neither hashed nor on the not-hashed list; decide and update cache.params", name)
		}
	}
	pt := reflect.TypeFor[params]()
	for i := 0; i < pt.NumField(); i++ {
		if name := pt.Field(i).Name; !hashed[name] {
			t.Errorf("cache.params.%s is not in the hashed list", name)
		}
	}
}

func TestEmbeddingInputIncludesSystem(t *testing.T) {
	in := EmbeddingInput(decode(t, base))
	for _, want := range []string{`"role":"system"`, `be brief`, `hi <there>`} {
		if !strings.Contains(in, want) {
			t.Errorf("embedding input %q lacks %q", in, want)
		}
	}
	if strings.Contains(in, `\u003c`) {
		t.Errorf("embedding input should not HTML-escape: %q", in)
	}
	if got := InputChars(decode(t, `{"model":"m","messages":[{"role":"user","content":"héllo"}]}`)); got != len(`[{"role":"user","content":"héllo"}]`)-1 {
		t.Errorf("InputChars counts runes, got %d", got)
	}
}
