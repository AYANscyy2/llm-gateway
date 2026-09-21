package ratelimit

import (
	"sync/atomic"
	"testing"
)

// The benchmarks measure reserve+reconcile with capacities large enough
// that nothing is ever rejected: the cost under test is locking, not
// policy. SameKey is the worst case (every goroutine serializes on one
// bucket mutex); ManyKeys shows what the map lock alone costs.

var benchLimits = Limits{RPM: 1 << 30, TPM: 1 << 30}

func BenchmarkReserveSameKey(b *testing.B) {
	l := New(Options{})
	b.ReportAllocs()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			res, err := l.Reserve(1, benchLimits, 500)
			if err != nil {
				b.Fatal(err)
			}
			res.Reconcile(400)
		}
	})
}

func BenchmarkReserveManyKeys(b *testing.B) {
	const keys = 1024
	l := New(Options{})
	var next atomic.Int64
	b.ReportAllocs()
	b.RunParallel(func(pb *testing.PB) {
		key := next.Add(1) % keys
		for pb.Next() {
			res, err := l.Reserve(key, benchLimits, 500)
			if err != nil {
				b.Fatal(err)
			}
			res.Reconcile(400)
		}
	})
}
