package bench

import (
	"math"
	"testing"
)

func near(a, b, eps float64) bool { return math.Abs(a-b) <= eps }

func TestWilson(t *testing.T) {
	lo, hi := Wilson(100, 100)
	if !near(lo, 0.963, 0.001) || hi != 1 {
		t.Fatalf("100/100: %v %v", lo, hi)
	}
	lo, hi = Wilson(50, 100)
	if !near(lo, 0.404, 0.001) || !near(hi, 0.596, 0.001) {
		t.Fatalf("50/100: %v %v", lo, hi)
	}
}

func TestQuantileMedianCV(t *testing.T) {
	xs := []float64{1, 2, 3, 4}
	if Median(xs) != 2.5 || Quantile(xs, 0) != 1 || Quantile(xs, 1) != 4 {
		t.Fatal("quantiles")
	}
	if !near(SD(xs), 1.2910, 1e-4) || !near(CV(xs), 1.2910/2.5, 1e-4) {
		t.Fatalf("sd %v", SD(xs))
	}
	var big []float64
	for i := 1; i <= 100; i++ {
		big = append(big, float64(i))
	}
	lo, hi := MedianCI(big)
	if lo != 41 || hi != 60 {
		t.Fatalf("median CI %v %v", lo, hi)
	}
}
