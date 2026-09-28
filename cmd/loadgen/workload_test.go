package main

import (
	"math"
	"strings"
	"sync"
	"testing"
)

func TestWorkloadShapes(t *testing.T) {
	tests := []struct {
		name       string
		w          workload
		wantRepeat bool
		wantHit    float64
	}{
		{"fixed", fixedWorkload{text: "q"}, true, 1},
		{"unique", uniqueWorkload{prefix: "p"}, false, 0},
		{"near-dup", nearDupWorkload{group: "g", dist: 0.03}, false, 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			a, b := tt.w.prompt(1), tt.w.prompt(2)
			if repeat := a == b; repeat != tt.wantRepeat {
				t.Errorf("prompt(1)==prompt(2) is %v, want %v (%q vs %q)", repeat, tt.wantRepeat, a, b)
			}
			if got := tt.w.expectedHitRate(); got != tt.wantHit {
				t.Errorf("expectedHitRate = %v, want %v", got, tt.wantHit)
			}
		})
	}
	// The near-dup workload must carry the mock's geometry tags, or the
	// semantic tier has nothing to match on.
	p := nearDupWorkload{group: "sem", dist: 0.03}.prompt(5)
	if !strings.Contains(p, "@group=sem") || !strings.Contains(p, "@dist=0.03") {
		t.Errorf("near-dup prompt lacks geometry tags: %q", p)
	}
}

// TestZipfSkewAndDeterminism: the draw distribution must actually be skewed
// (a uniform corpus would make the hit-rate scenario meaningless), and two
// generators built from the same seed must draw the same prompts.
func TestZipfSkewAndDeterminism(t *testing.T) {
	const n = 200
	a := newZipfWorkload("t", 1000, 1.1, 0, 0, 42)
	b := newZipfWorkload("t", 1000, 1.1, 0, 0, 42)
	counts := map[string]int{}
	for i := range n {
		pa, pb := a.prompt(i), b.prompt(i)
		if pa != pb {
			t.Fatalf("same seed drew different prompts at %d: %q vs %q", i, pa, pb)
		}
		counts[pa]++
	}
	var maxCount int
	for _, c := range counts {
		maxCount = max(maxCount, c)
	}
	if maxCount < 3 {
		t.Errorf("most common prompt appeared %d times in %d draws; the distribution is not skewed", maxCount, n)
	}
	if len(counts) >= n {
		t.Errorf("%d distinct prompts in %d draws: nothing repeated", len(counts), n)
	}
	// A different seed must not reproduce the same sequence.
	c := newZipfWorkload("t", 1000, 1.1, 0, 0, 43)
	same := 0
	for i := range n {
		if c.prompt(i) == a.prompt(i) {
			same++
		}
	}
	if same == n {
		t.Error("a different seed produced an identical sequence")
	}
}

func TestZipfMixRatios(t *testing.T) {
	w := newZipfWorkload("t", 500, 1.1, 0.2, 0.2, stableSeed("mix"))
	const n = 20000
	var unique, nearDup, verbatim int
	for i := range n {
		p := w.prompt(i)
		switch {
		case strings.HasPrefix(p, "one-off"):
			unique++
		case strings.Contains(p, "@dist="):
			nearDup++
		default:
			verbatim++
		}
	}
	for _, c := range []struct {
		name string
		got  int
		want float64
	}{{"unique", unique, 0.2}, {"near-dup", nearDup, 0.2}, {"verbatim", verbatim, 0.6}} {
		frac := float64(c.got) / n
		if math.Abs(frac-c.want) > 0.02 {
			t.Errorf("%s share = %.3f, want %.2f", c.name, frac, c.want)
		}
	}
	if got := w.expectedHitRate(); math.Abs(got-0.8) > 1e-9 {
		t.Errorf("expectedHitRate = %v, want 0.8", got)
	}
}

// TestZipfConcurrent: prompts are drawn from many goroutines at the rates
// being measured, so a shared unguarded generator would be a data race.
func TestZipfConcurrent(t *testing.T) {
	w := newZipfWorkload("t", 100, 1.2, 0.2, 0.2, 7)
	var wg sync.WaitGroup
	for g := range 8 {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := range 500 {
				_ = w.prompt(g*500 + i)
			}
		}(g)
	}
	wg.Wait()
}

func TestPadToKeepsPromptStable(t *testing.T) {
	a, b := padTo("same question", 512), padTo("same question", 512)
	if a != b {
		t.Fatal("padding is not deterministic; it would break the exact cache tier")
	}
	if len(a) < 512 {
		t.Errorf("len = %d, want >= 512", len(a))
	}
	if got := padTo(strings.Repeat("x", 600), 512); len(got) != 600 {
		t.Errorf("padTo shortened a long prompt: %d", len(got))
	}
}

func TestStableSeedIsStable(t *testing.T) {
	first, second := stableSeed("gw-json"), stableSeed("gw-json")
	if first != second {
		t.Errorf("seed is not stable across calls: %v vs %v", first, second)
	}
	if stableSeed("gw-json") == stableSeed("gw-stream") {
		t.Error("different scenarios must not share a seed")
	}
}

// TestRepetitionsDoNotReplayPrompts is a regression test for a real defect in
// the first full benchmark run: every repetition of a scenario generated the
// same prompts, so repetition 2 of "no prompt ever repeats" found repetition
// 1's answers in the cache. Run 3 of cache-miss was 88% cache hits, and the
// median across repetitions was reported as the miss path.
func TestRepetitionsDoNotReplayPrompts(t *testing.T) {
	all := scenarios()
	for _, name := range []string{"cache-miss", "gw-json", "hitrate-zipf"} {
		t.Run(name, func(t *testing.T) {
			sc, ok := all[name]
			if !ok {
				t.Fatalf("scenario %q missing", name)
			}
			first, second := sc.Workload(1), sc.Workload(2)
			overlap := 0
			for i := range 200 {
				if first.prompt(i) == second.prompt(i) {
					overlap++
				}
			}
			if overlap > 0 {
				t.Errorf("%d of 200 prompts repeat across repetitions; repetition 2 would measure a cache warmed by repetition 1", overlap)
			}
		})
	}
	// A scenario whose whole point is repetition must still repeat.
	sc := all["cache-exact-hit"]
	if sc.Workload(1).prompt(0) != sc.Workload(2).prompt(7) {
		t.Error("cache-exact-hit must send the same prompt in every repetition")
	}
}
