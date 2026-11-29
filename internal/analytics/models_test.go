package analytics

import (
	"errors"
	"math"
	"testing"
)

func TestSafeAddInt64_OverflowAndNormal(t *testing.T) {
	if got, err := SafeAddInt64(1000, -400); err != nil || got != 600 {
		t.Fatalf("expected 600, got %d (err=%v)", got, err)
	}
	if _, err := SafeAddInt64(math.MaxInt64, 1); !errors.Is(err, ErrArithmeticOverflow) {
		t.Fatalf("expected ErrArithmeticOverflow on MaxInt64+1, got %v", err)
	}
	if _, err := SafeAddInt64(math.MinInt64, -1); !errors.Is(err, ErrArithmeticOverflow) {
		t.Fatalf("expected ErrArithmeticOverflow on MinInt64-1, got %v", err)
	}
}

func TestComputeShareBps_ZeroAndLargeAmounts(t *testing.T) {
	tests := []struct {
		name    string
		part    int64
		total   int64
		wantBps int64
		wantPct string
	}{
		{"zero denominator", -5000, 0, 0, "0.00"},
		{"zero numerator", 0, -10000, 0, "0.00"},
		{"both zero", 0, 0, 0, "0.00"},
		{"exact 60 percent negative expenses", -60000, -100000, 6000, "60.00"},
		{"exact 100 percent", -100000, -100000, 10000, "100.00"},
		{"one third rounding", -1, -3, 3333, "33.33"},
		{"two thirds rounding", -2, -3, 6667, "66.67"},
		{"huge 64-bit amounts without overflow", math.MaxInt64 / 2, math.MaxInt64, 5000, "50.00"},
		{"min int64 safe abs", math.MinInt64, math.MinInt64, 10000, "100.00"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			bps, pct := ComputeShareBps(tc.part, tc.total)
			if bps != tc.wantBps || pct != tc.wantPct {
				t.Errorf("ComputeShareBps(%d, %d) = (%d, %q); want (%d, %q)", tc.part, tc.total, bps, pct, tc.wantBps, tc.wantPct)
			}
		})
	}
}

func TestEscapeLikePattern(t *testing.T) {
	got := EscapeLikePattern(`100%_off\test`)
	want := `100\%\_off\\test`
	if got != want {
		t.Fatalf("EscapeLikePattern = %q, want %q", got, want)
	}
}
