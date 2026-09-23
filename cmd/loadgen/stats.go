package main

import (
	"math"
	"slices"
	"time"
)

// Dist is a full sample set. Every sample is kept: a run of 60s at 400rps
// is 24k durations, ~200KB, and keeping them means the percentiles are
// exact rather than interpolated out of histogram buckets. That matters
// most at p99, which is where a histogram's error is largest and where the
// interesting behaviour is.
type Dist []time.Duration

// Summary is the reported shape of a Dist. Durations are microseconds so
// the JSON is readable and no unit is implied by a bare integer.
type Summary struct {
	Count  int     `json:"count"`
	MinUS  int64   `json:"min_us"`
	P50US  int64   `json:"p50_us"`
	P90US  int64   `json:"p90_us"`
	P95US  int64   `json:"p95_us"`
	P99US  int64   `json:"p99_us"`
	MaxUS  int64   `json:"max_us"`
	MeanUS float64 `json:"mean_us"`
}

// Percentile returns the p-th percentile (0 < p <= 100) by nearest rank on
// the sorted sample: the smallest value at or above which p% of samples
// lie. No interpolation, so every reported number is a value that actually
// occurred. d must be sorted.
func (d Dist) Percentile(p float64) time.Duration {
	if len(d) == 0 {
		return 0
	}
	if p <= 0 {
		return d[0]
	}
	rank := int(math.Ceil(p / 100 * float64(len(d))))
	if rank < 1 {
		rank = 1
	}
	if rank > len(d) {
		rank = len(d)
	}
	return d[rank-1]
}

// Summarize sorts a copy of d and reports it. An empty Dist summarizes to
// a zero Count, which the renderer shows as "-" rather than as a zero
// latency.
func (d Dist) Summarize() Summary {
	if len(d) == 0 {
		return Summary{}
	}
	s := slices.Clone(d)
	slices.Sort(s)
	var total float64
	for _, v := range s {
		total += float64(v.Microseconds())
	}
	return Summary{
		Count:  len(s),
		MinUS:  s[0].Microseconds(),
		P50US:  s.Percentile(50).Microseconds(),
		P90US:  s.Percentile(90).Microseconds(),
		P95US:  s.Percentile(95).Microseconds(),
		P99US:  s.Percentile(99).Microseconds(),
		MaxUS:  s[len(s)-1].Microseconds(),
		MeanUS: total / float64(len(s)),
	}
}

// medianSummary reduces the per-run summaries of one scenario to the
// median run, field by field, plus the min and max seen for each field.
// Taking the median of each percentile independently (rather than picking
// one "median run") keeps a run that was unlucky in only one percentile
// from dragging the rest with it; the spread is reported alongside so the
// reader can see when the runs disagreed.
type Spread struct {
	Median Summary `json:"median"`
	Min    Summary `json:"min"`
	Max    Summary `json:"max"`
	Runs   int     `json:"runs"`
}

func medianSummary(runs []Summary) Spread {
	sp := Spread{Runs: len(runs)}
	if len(runs) == 0 {
		return sp
	}
	pick := func(get func(Summary) int64, set func(*Summary, int64)) {
		vals := make([]int64, 0, len(runs))
		for _, r := range runs {
			vals = append(vals, get(r))
		}
		slices.Sort(vals)
		set(&sp.Median, medianInt64(vals))
		set(&sp.Min, vals[0])
		set(&sp.Max, vals[len(vals)-1])
	}
	pick(func(s Summary) int64 { return int64(s.Count) }, func(s *Summary, v int64) { s.Count = int(v) })
	pick(func(s Summary) int64 { return s.MinUS }, func(s *Summary, v int64) { s.MinUS = v })
	pick(func(s Summary) int64 { return s.P50US }, func(s *Summary, v int64) { s.P50US = v })
	pick(func(s Summary) int64 { return s.P90US }, func(s *Summary, v int64) { s.P90US = v })
	pick(func(s Summary) int64 { return s.P95US }, func(s *Summary, v int64) { s.P95US = v })
	pick(func(s Summary) int64 { return s.P99US }, func(s *Summary, v int64) { s.P99US = v })
	pick(func(s Summary) int64 { return s.MaxUS }, func(s *Summary, v int64) { s.MaxUS = v })
	means := make([]float64, 0, len(runs))
	for _, r := range runs {
		means = append(means, r.MeanUS)
	}
	slices.Sort(means)
	sp.Median.MeanUS = medianFloat(means)
	sp.Min.MeanUS, sp.Max.MeanUS = means[0], means[len(means)-1]
	return sp
}

// medianInt64 is the midpoint of an odd-length sorted slice and the lower
// of the two middle values otherwise: with 2 runs "median" is not really
// defined, and the lower one is at least a value that occurred.
func medianInt64(sorted []int64) int64 {
	if len(sorted) == 0 {
		return 0
	}
	return sorted[(len(sorted)-1)/2]
}

func medianFloat(sorted []float64) float64 {
	if len(sorted) == 0 {
		return 0
	}
	return sorted[(len(sorted)-1)/2]
}
