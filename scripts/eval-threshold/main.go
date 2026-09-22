// Command eval-threshold measures how a cosine-similarity threshold
// separates paraphrases (should hit) from near-miss prompts that mean
// something else (must not hit), against a real embedding model.
//
//	OPENAI_API_KEY=... go run ./scripts/eval-threshold
//	  [-base-url https://api.openai.com] [-model text-embedding-3-small]
//	  [-dims 1536] [-pairs scripts/eval-threshold/pairs.json]
//
// It is run by hand, costs money, and is never part of compose or make
// verify. Each pair is embedded exactly the way the gateway embeds a
// request (cache.EmbeddingInput over a system + user message list), then
// precision, recall and F1 are reported per threshold. The default
// cache.threshold in config.yaml must cite a run of this in DECISIONS.md.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"math"
	"os"
	"sort"
	"time"

	"llmgw/internal/cache"
	"llmgw/internal/mockprovider"
	"llmgw/internal/openai"
	"llmgw/internal/provider/openaicompat"
)

type pair struct {
	A    string `json:"a"`
	B    string `json:"b"`
	Same bool   `json:"same"`
}

type dataset struct {
	System string `json:"system"`
	Pairs  []pair `json:"pairs"`
}

// scored is one pair with its measured similarity.
type scored struct {
	pair
	Sim float64
}

// stats is precision/recall at one threshold, treating "same" as positive.
type stats struct {
	Threshold           float64
	TP, FP, FN, TN      int
	Precision, Recall   float64
	F1                  float64
	FalseHits, MissedHi []scored
}

func main() {
	baseURL := flag.String("base-url", "https://api.openai.com", "OpenAI-compatible base URL")
	model := flag.String("model", "text-embedding-3-small", "embedding model")
	dims := flag.Int("dims", 1536, "embedding dimensions (0 = model default)")
	pairsPath := flag.String("pairs", "scripts/eval-threshold/pairs.json", "labeled pairs")
	flag.Parse()
	if err := run(*baseURL, *model, *dims, *pairsPath); err != nil {
		fmt.Fprintln(os.Stderr, "eval-threshold:", err)
		os.Exit(1)
	}
}

func run(baseURL, model string, dims int, pairsPath string) error {
	key := os.Getenv("OPENAI_API_KEY")
	if key == "" {
		return fmt.Errorf("OPENAI_API_KEY is not set")
	}
	raw, err := os.ReadFile(pairsPath)
	if err != nil {
		return err
	}
	var ds dataset
	if err := json.Unmarshal(raw, &ds); err != nil {
		return fmt.Errorf("parse %s: %w", pairsPath, err)
	}
	client := openaicompat.New(baseURL, key, 30*time.Second)
	ctx := context.Background()
	embed := func(user string) ([]float32, error) {
		req := &openai.ChatRequest{Messages: []openai.Message{{Role: "system", Content: ds.System}, {Role: "user", Content: user}}}
		e, err := client.Embed(ctx, model, cache.EmbeddingInput(req), dims)
		return e.Vector, err
	}
	var results []scored
	for i, p := range ds.Pairs {
		a, err := embed(p.A)
		if err != nil {
			return fmt.Errorf("pair %d: %w", i, err)
		}
		b, err := embed(p.B)
		if err != nil {
			return fmt.Errorf("pair %d: %w", i, err)
		}
		results = append(results, scored{pair: p, Sim: mockprovider.Cosine(a, b)})
	}
	report(os.Stdout, model, dims, results)
	return nil
}

// evaluate scores every threshold in [lo, hi] at step against results.
func evaluate(results []scored, lo, hi, step float64) []stats {
	var out []stats
	for th := lo; th <= hi+1e-9; th += step {
		s := stats{Threshold: math.Round(th*1000) / 1000}
		for _, r := range results {
			hit := r.Sim >= s.Threshold
			switch {
			case hit && r.Same:
				s.TP++
			case hit && !r.Same:
				s.FP++
				s.FalseHits = append(s.FalseHits, r)
			case !hit && r.Same:
				s.FN++
				s.MissedHi = append(s.MissedHi, r)
			default:
				s.TN++
			}
		}
		if s.TP+s.FP > 0 {
			s.Precision = float64(s.TP) / float64(s.TP+s.FP)
		}
		if s.TP+s.FN > 0 {
			s.Recall = float64(s.TP) / float64(s.TP+s.FN)
		}
		if s.Precision+s.Recall > 0 {
			s.F1 = 2 * s.Precision * s.Recall / (s.Precision + s.Recall)
		}
		out = append(out, s)
	}
	return out
}

func report(w *os.File, model string, dims int, results []scored) {
	sort.Slice(results, func(i, j int) bool { return results[i].Sim > results[j].Sim })
	fmt.Fprintf(w, "model=%s dims=%d pairs=%d\n\n", model, dims, len(results))
	fmt.Fprintln(w, "similarity  same   a | b")
	for _, r := range results {
		fmt.Fprintf(w, "%.4f      %-5v  %s | %s\n", r.Sim, r.Same, r.A, r.B)
	}
	fmt.Fprintln(w)
	fmt.Fprintln(w, "threshold  precision  recall  f1     false-hits  missed")
	for _, s := range evaluate(results, 0.80, 0.99, 0.01) {
		fmt.Fprintf(w, "%.2f       %.3f      %.3f   %.3f  %-11d %d\n", s.Threshold, s.Precision, s.Recall, s.F1, s.FP, s.FN)
	}
	fmt.Fprintln(w)
	fmt.Fprintln(w, "A cache must never serve a wrong answer: pick the lowest threshold with no false hits, then check recall.")
}
