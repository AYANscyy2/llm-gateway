package main

import (
	"testing"
	"time"
)

func ds(vals ...int) Dist {
	d := make(Dist, 0, len(vals))
	for _, v := range vals {
		d = append(d, time.Duration(v)*time.Microsecond)
	}
	return d
}

func TestPercentileNearestRank(t *testing.T) {
	// 1..100 sorted: the nearest-rank p-th percentile is exactly p.
	hundred := make(Dist, 0, 100)
	for i := 1; i <= 100; i++ {
		hundred = append(hundred, time.Duration(i)*time.Microsecond)
	}
	tests := []struct {
		name string
		d    Dist
		p    float64
		want time.Duration
	}{
		{"empty", nil, 50, 0},
		{"single p50", ds(7), 50, 7 * time.Microsecond},
		{"single p99", ds(7), 99, 7 * time.Microsecond},
		{"two p50", ds(10, 20), 50, 10 * time.Microsecond},
		{"two p51", ds(10, 20), 51, 20 * time.Microsecond},
		{"hundred p50", hundred, 50, 50 * time.Microsecond},
		{"hundred p95", hundred, 95, 95 * time.Microsecond},
		{"hundred p99", hundred, 99, 99 * time.Microsecond},
		{"hundred p100", hundred, 100, 100 * time.Microsecond},
		{"clamped low", hundred, 0, 1 * time.Microsecond},
		{"clamped high", hundred, 250, 100 * time.Microsecond},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.d.Percentile(tt.p); got != tt.want {
				t.Errorf("Percentile(%v) = %v, want %v", tt.p, got, tt.want)
			}
		})
	}
}

// TestPercentileIsAnObservedValue: nearest rank never interpolates, so every
// number reported actually happened. With 1001 samples where one is huge,
// p99 must be a real sample, not a blend.
func TestPercentileIsAnObservedValue(t *testing.T) {
	d := make(Dist, 0, 1001)
	for i := range 1000 {
		d = append(d, time.Duration(i)*time.Microsecond)
	}
	d = append(d, time.Hour)
	s := d.Summarize()
	if s.Count != 1001 {
		t.Fatalf("Count = %d", s.Count)
	}
	if s.MaxUS != time.Hour.Microseconds() {
		t.Errorf("Max = %d, want the outlier", s.MaxUS)
	}
	// 1001 samples: rank ceil(0.99*1001) = 991 -> the 991st smallest, 990µs.
	if s.P99US != 990 {
		t.Errorf("P99 = %d, want 990", s.P99US)
	}
}

func TestSummarizeEmpty(t *testing.T) {
	var d Dist
	if got := d.Summarize(); got != (Summary{}) {
		t.Errorf("empty Summarize = %+v, want zero", got)
	}
}

func TestSummarizeDoesNotMutate(t *testing.T) {
	d := ds(30, 10, 20)
	_ = d.Summarize()
	if d[0] != 30*time.Microsecond {
		t.Errorf("Summarize sorted the caller's slice: %v", d)
	}
}

func TestMedianSummary(t *testing.T) {
	runs := []Summary{
		{Count: 10, P50US: 100, P99US: 900, MeanUS: 150},
		{Count: 10, P50US: 110, P99US: 700, MeanUS: 160},
		{Count: 10, P50US: 105, P99US: 800, MeanUS: 155},
	}
	sp := medianSummary(runs)
	if sp.Runs != 3 {
		t.Fatalf("Runs = %d", sp.Runs)
	}
	// Each field's median is taken independently, so the median p50 and the
	// median p99 may come from different runs.
	if sp.Median.P50US != 105 || sp.Median.P99US != 800 {
		t.Errorf("median = p50 %d p99 %d, want 105/800", sp.Median.P50US, sp.Median.P99US)
	}
	if sp.Min.P99US != 700 || sp.Max.P99US != 900 {
		t.Errorf("spread = %d–%d, want 700–900", sp.Min.P99US, sp.Max.P99US)
	}
	if sp.Median.MeanUS != 155 {
		t.Errorf("median mean = %v, want 155", sp.Median.MeanUS)
	}
	if got := medianSummary(nil); got.Runs != 0 {
		t.Errorf("medianSummary(nil) = %+v", got)
	}
}
