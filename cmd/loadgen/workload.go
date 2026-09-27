package main

import (
	"fmt"
	"math/rand/v2"
	"strings"
	"sync"
)

// A workload turns a request index into a prompt. Which prompts repeat, and
// how nearly they repeat, is the only thing that decides a cache hit rate —
// so the hit rate a benchmark reports is a property of the workload, not of
// the gateway. Each workload below states what it is designed to hit.
type workload interface {
	// prompt returns the user message for request i. It must be safe to
	// call from many goroutines at once.
	prompt(i int) string
	// expectedHitRate is the fraction of requests the cache should serve if
	// the system works, computed from the generator's own distribution.
	// Comparing it to the measured rate is the actual check.
	expectedHitRate() float64
	describe() string
}

// fixedWorkload sends one prompt forever: after the first write lands,
// every later request is an exact-tier hit.
type fixedWorkload struct{ text string }

func (f fixedWorkload) prompt(int) string        { return f.text }
func (f fixedWorkload) expectedHitRate() float64 { return 1 }
func (f fixedWorkload) describe() string         { return "fixed: one prompt, every repeat is an exact hit" }

// uniqueWorkload never repeats: every request is a miss, which is the path
// that pays for an embedding call.
type uniqueWorkload struct{ prefix string }

func (u uniqueWorkload) prompt(i int) string {
	return fmt.Sprintf("%s unique request %d: summarize the following passage in one sentence", u.prefix, i)
}
func (u uniqueWorkload) expectedHitRate() float64 { return 0 }
func (u uniqueWorkload) describe() string         { return "unique: no prompt repeats, every request misses" }

// nearDupWorkload sends paraphrases of one primed prompt: same mock
// embedding group, a distance under the model's threshold, and text that
// differs, so the exact tier misses and the semantic tier hits.
//
// The primed entry has to be the group's centroid (no @dist tag), not
// another paraphrase. Two members of a group at distances d1 and d2 sit at
// cosine ≈ (1-d1)(1-d2) from *each other* (their perturbations are
// independent), so two 0.97 paraphrases are only 0.94 apart — below the
// 0.95 threshold. Priming with a paraphrase would make every request a miss
// and the scenario would quietly measure the wrong path.
type nearDupWorkload struct {
	group string
	dist  float64
}

func (n nearDupWorkload) prompt(i int) string {
	return fmt.Sprintf("@group=%s @dist=%.2f paraphrase number %d of the same question", n.group, n.dist, i)
}

// primePrompt is the entry the run's paraphrases must hit.
func (n nearDupWorkload) primePrompt() string {
	return fmt.Sprintf("@group=%s the original question", n.group)
}
func (n nearDupWorkload) expectedHitRate() float64 { return 1 }
func (n nearDupWorkload) describe() string {
	return fmt.Sprintf("near-dup: every prompt is distinct text at cosine %.2f from the primed entry", 1-n.dist)
}

// zipfWorkload is the realistic mix: a Zipf-distributed choice over a
// corpus of prompts, where each draw is sent verbatim (exact-hit candidate),
// as a near-duplicate paraphrase (semantic-hit candidate), or replaced by a
// never-seen prompt.
//
// Go note: math/rand/v2's Zipf generator is not safe for concurrent use, and
// one shared mutex around it would serialise every request-issuing goroutine
// at exactly the rates being measured. The generator is therefore sharded:
// the request index picks one of 64 independently seeded shards, each with
// its own small lock. Requests are issued from many goroutines and nothing
// guarantees one goroutine per shard, so the lock is still needed; what
// sharding buys is that the contention is spread 64 ways. Seeding is derived
// from the scenario name, so a run draws the same prompts every time.
type zipfWorkload struct {
	// ns namespaces the corpus so that a later repetition of the same
	// scenario does not inherit the cache the previous one filled. Without
	// it, repetition 2 measures a warm cache and repetition 3 a warmer one,
	// and the three are no longer three samples of the same experiment.
	ns         string
	corpus     int
	s          float64 // Zipf exponent; higher = more skewed
	nearDupPct float64
	uniquePct  float64
	seed       uint64
	// pool holds one generator per shard; requests pick a shard by index.
	pool []*zipfShard
}

type zipfShard struct {
	mu sync.Mutex
	z  *rand.Zipf
	r  *rand.Rand
}

// draw returns a Zipf-distributed index and a uniform roll under the shard's
// lock, so the two come from the same deterministic stream.
func (s *zipfShard) draw() (uint64, float64, uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.z.Uint64(), s.r.Float64(), s.r.Uint64()
}

const zipfShards = 64

func newZipfWorkload(ns string, corpus int, s, nearDupPct, uniquePct float64, seed uint64) *zipfWorkload {
	w := &zipfWorkload{ns: ns, corpus: corpus, s: s, nearDupPct: nearDupPct, uniquePct: uniquePct, seed: seed}
	for i := range zipfShards {
		r := rand.New(rand.NewPCG(seed, uint64(i)))
		// v=1, imax=corpus-1: draws land in [0, corpus-1] with
		// P(k) proportional to 1/(k+1)^s.
		w.pool = append(w.pool, &zipfShard{z: rand.NewZipf(r, s, 1, uint64(corpus-1)), r: r})
	}
	return w
}

func (w *zipfWorkload) prompt(i int) string {
	k, roll, nonce := w.pool[i%zipfShards].draw()
	switch {
	case roll < w.uniquePct:
		return fmt.Sprintf("one-off question %s-%d-%d about an unrelated topic", w.ns, i, nonce)
	case roll < w.uniquePct+w.nearDupPct:
		return fmt.Sprintf("@group=z%s%d @dist=0.03 rephrased question %s-%d asked a different way (%d)", w.ns, k, w.ns, k, i)
	default:
		return fmt.Sprintf("@group=z%s%d question %s-%d: explain the topic briefly", w.ns, k, w.ns, k)
	}
}

// expectedHitRate: an exact draw hits once its key has been seen before, a
// near-dup draw hits once its group's base prompt has been seen, and a
// unique draw never hits. With a long enough run relative to the corpus the
// warm-up misses are a small correction, so the expectation is simply the
// share of draws that are not unique. The renderer prints measured against
// this and says which way a gap points.
func (w *zipfWorkload) expectedHitRate() float64 { return 1 - w.uniquePct }

func (w *zipfWorkload) describe() string {
	return fmt.Sprintf("zipf(s=%.2f) over %d prompts: %.0f%% unique, %.0f%% near-dup paraphrase, %.0f%% verbatim repeat",
		w.s, w.corpus, w.uniquePct*100, w.nearDupPct*100, (1-w.uniquePct-w.nearDupPct)*100)
}

// padTo pads a prompt with filler so that prompt size (and so the token
// estimate the limiter reserves against) is the same across scenarios.
func padTo(s string, n int) string {
	if len(s) >= n {
		return s
	}
	var b strings.Builder
	b.WriteString(s)
	// The filler is stable text, not random: a random tail would change the
	// exact-tier hash and quietly turn a hit workload into a miss workload.
	for b.Len() < n {
		b.WriteString(" context")
	}
	return b.String()
}

// stableSeed derives a run seed from a scenario name, so two runs of the
// same scenario draw the same prompts and two different scenarios do not.
// FNV-1a by hand rather than hash/maphash, whose seed is process-random and
// would make runs unreproducible.
func stableSeed(name string) uint64 {
	sum := uint64(14695981039346656037)
	for _, b := range []byte(name) {
		sum = (sum ^ uint64(b)) * 1099511628211
	}
	return sum
}
