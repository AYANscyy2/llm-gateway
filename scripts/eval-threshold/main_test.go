package main

import "testing"

func TestEvaluate(t *testing.T) {
	results := []scored{
		{pair{"a", "a'", true}, 0.97},
		{pair{"b", "b'", true}, 0.93},
		{pair{"c", "c-not", false}, 0.94},
		{pair{"d", "d-not", false}, 0.85},
	}
	got := evaluate(results, 0.90, 0.96, 0.02) // 0.90, 0.92, 0.94, 0.96
	want := []struct{ tp, fp, fn, tn int }{{2, 1, 0, 1}, {2, 1, 0, 1}, {1, 1, 1, 1}, {1, 0, 1, 2}}
	if len(got) != len(want) {
		t.Fatalf("got %d thresholds, want %d", len(got), len(want))
	}
	for i, s := range got {
		w := want[i]
		if s.TP != w.tp || s.FP != w.fp || s.FN != w.fn || s.TN != w.tn {
			t.Errorf("threshold %.2f: tp/fp/fn/tn = %d/%d/%d/%d, want %d/%d/%d/%d", s.Threshold, s.TP, s.FP, s.FN, s.TN, w.tp, w.fp, w.fn, w.tn)
		}
	}
	// At 0.96: precision 1, recall 0.5, F1 2/3.
	last := got[3]
	if last.Precision != 1 || last.Recall != 0.5 || last.F1 < 0.666 || last.F1 > 0.667 {
		t.Errorf("0.96: p=%v r=%v f1=%v", last.Precision, last.Recall, last.F1)
	}
	if len(got[2].FalseHits) != 1 || got[2].FalseHits[0].A != "c" || len(got[2].MissedHi) != 1 || got[2].MissedHi[0].A != "b" {
		t.Errorf("0.94 detail lists: %+v %+v", got[2].FalseHits, got[2].MissedHi)
	}
}
