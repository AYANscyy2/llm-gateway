package breaker

import (
	"testing"
	"time"
)

// Every request consults one breaker per target it considers, so Allow sits
// on the hot path. The open case is the one that replaces a load-test
// scenario: skipping an open target is a lock plus a comparison, which is
// not worth a 60-second run to establish, but is worth a number.
func BenchmarkAllow(b *testing.B) {
	cases := []struct {
		name  string
		setup func() *Breaker
	}{
		{"closed", func() *Breaker { return New(Options{FailureThreshold: 5, Cooldown: time.Minute}) }},
		{"open", func() *Breaker {
			br := New(Options{FailureThreshold: 1, Cooldown: time.Hour})
			br.Allow()
			br.Failure()
			return br
		}},
	}
	for _, c := range cases {
		b.Run(c.name, func(b *testing.B) {
			br := c.setup()
			open := br.State() == Open
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				if br.Allow() && !open {
					br.Success()
				}
			}
		})
	}
}

// BenchmarkAllowParallel is the contended case: one target serving many
// concurrent requests all consulting the same breaker.
func BenchmarkAllowParallel(b *testing.B) {
	br := New(Options{FailureThreshold: 1000000, Cooldown: time.Minute})
	b.ReportAllocs()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			if br.Allow() {
				br.Success()
			}
		}
	})
}
