package mockprovider

import (
	"encoding/binary"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"io"
	"math"
	"math/rand/v2"
	"net/http"
	"regexp"
	"strconv"
	"strings"
)

// Embedding geometry controls, written inside the input text (the gateway
// embeds the canonical message list, so tags in a message's content reach
// the mock intact):
//
//	@group=NAME   the vector lies near a hash-seeded centroid for NAME
//	@dist=D       cosine similarity to that centroid is exactly 1-D
//
// Inputs with no @group tag get a hash-seeded unit vector of their own,
// which in high dimension is nearly orthogonal to everything else. Two
// members of one group with distances d1 and d2 have similarity
// ≈ (1-d1)(1-d2), since their perturbation directions are independent
// random vectors and therefore nearly orthogonal. Plain hash-seeded
// vectors alone could not express "near duplicate" at all.
var (
	groupTag = regexp.MustCompile(`@group=([A-Za-z0-9_-]+)`)
	distTag  = regexp.MustCompile(`@dist=([0-9.]+)`)
)

const defaultEmbeddingDims = 1536

type embedRequest struct {
	Model      string          `json:"model"`
	Input      json.RawMessage `json:"input"`
	Dimensions int             `json:"dimensions"`
}

// openaiEmbeddings serves POST /v1/embeddings for a single string input
// (or a one-element array). X-Mock-Status and X-Mock-Latency apply, and
// scripts keyed by the embedding model name do too.
func (m *Mock) openaiEmbeddings(w http.ResponseWriter, r *http.Request) {
	if !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ") {
		openaiError(w, http.StatusUnauthorized, "invalid_request_error", "invalid_api_key", "missing bearer token")
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
	if err != nil {
		openaiError(w, http.StatusBadRequest, "invalid_request_error", "", "read body: "+err.Error())
		return
	}
	var req embedRequest
	if err := json.Unmarshal(body, &req); err != nil {
		openaiError(w, http.StatusBadRequest, "invalid_request_error", "", "invalid json: "+err.Error())
		return
	}
	input, err := embeddingInput(req.Input)
	if err != nil {
		openaiError(w, http.StatusBadRequest, "invalid_request_error", "", err.Error())
		return
	}
	m.step(r, req.Model)
	c, err := parseControls(r)
	if err != nil {
		openaiError(w, http.StatusBadRequest, "invalid_request_error", "invalid_control", err.Error())
		return
	}
	if !m.waitLatency(r, c.latency) {
		return
	}
	if c.status != 0 {
		typ, code := "server_error", ""
		if c.status == http.StatusTooManyRequests {
			typ, code = "rate_limit_error", "rate_limit_exceeded"
		}
		openaiError(w, c.status, typ, code, fmt.Sprintf("forced status %d", c.status))
		return
	}
	dims := req.Dimensions
	if dims <= 0 {
		dims = defaultEmbeddingDims
	}
	tokens := len(strings.Fields(input))
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"object": "list",
		"data":   []map[string]any{{"object": "embedding", "index": 0, "embedding": Embed(input, dims)}},
		"model":  req.Model,
		"usage":  map[string]int{"prompt_tokens": tokens, "total_tokens": tokens},
	})
}

func embeddingInput(raw json.RawMessage) (string, error) {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s, nil
	}
	var many []string
	if json.Unmarshal(raw, &many) == nil && len(many) == 1 {
		return many[0], nil
	}
	return "", fmt.Errorf("input must be a string or a one-element array of strings")
}

// Embed is the deterministic geometry behind the endpoint, exported so
// tests that seed a database directly produce the same vectors the
// endpoint would.
func Embed(input string, dims int) []float32 {
	g := groupTag.FindStringSubmatch(input)
	if g == nil {
		return unitVector("input:"+input, dims, nil)
	}
	centroid := unitVector("group:"+g[1], dims, nil)
	dist := 0.0
	if d := distTag.FindStringSubmatch(input); d != nil {
		dist, _ = strconv.ParseFloat(d[1], 64)
	}
	dist = math.Max(0, math.Min(dist, 1))
	if dist == 0 {
		return centroid
	}
	// v = cos·c + sin·p with p ⟂ c, so <v,c> = cos = 1 - dist exactly.
	p := unitVector("perturb:"+input, dims, centroid)
	cos := 1 - dist
	sin := math.Sqrt(1 - cos*cos)
	out := make([]float32, dims)
	for i := range out {
		out[i] = float32(cos*float64(centroid[i]) + sin*float64(p[i]))
	}
	return out
}

// unitVector is a seeded random unit vector; with orthogonalTo set it is
// first made orthogonal to that vector (Gram-Schmidt), then normalized.
func unitVector(seed string, dims int, orthogonalTo []float32) []float32 {
	h := fnv.New64a()
	_, _ = io.WriteString(h, seed)
	var s [32]byte
	binary.LittleEndian.PutUint64(s[:], h.Sum64())
	rng := rand.New(rand.NewChaCha8(s))
	v := make([]float64, dims)
	for i := range v {
		v[i] = rng.NormFloat64()
	}
	if orthogonalTo != nil {
		dot := 0.0
		for i := range v {
			dot += v[i] * float64(orthogonalTo[i])
		}
		for i := range v {
			v[i] -= dot * float64(orthogonalTo[i])
		}
	}
	norm := 0.0
	for _, x := range v {
		norm += x * x
	}
	norm = math.Sqrt(norm)
	out := make([]float32, dims)
	for i := range v {
		out[i] = float32(v[i] / norm)
	}
	return out
}

// Cosine is the similarity the gateway's semantic tier computes; tests
// use it to assert the geometry above.
func Cosine(a, b []float32) float64 {
	var dot, na, nb float64
	for i := range a {
		dot += float64(a[i]) * float64(b[i])
		na += float64(a[i]) * float64(a[i])
		nb += float64(b[i]) * float64(b[i])
	}
	return dot / (math.Sqrt(na) * math.Sqrt(nb))
}
