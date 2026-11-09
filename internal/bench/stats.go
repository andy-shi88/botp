// Package bench holds the shared pieces of the R1–R9 experiment harness:
// the raw CSV schema, statistics, server/chain clients and report writers.
package bench

import (
	"fmt"
	"math"
	"sort"
)

func sorted(xs []float64) []float64 {
	s := make([]float64, len(xs))
	copy(s, xs)
	sort.Float64s(s)
	return s
}

// Quantile uses linear interpolation between order statistics (R type 7).
func Quantile(xs []float64, q float64) float64 {
	if len(xs) == 0 {
		return math.NaN()
	}
	s := sorted(xs)
	if len(s) == 1 {
		return s[0]
	}
	h := (float64(len(s)) - 1) * q
	lo := math.Floor(h)
	hi := math.Ceil(h)
	return s[int(lo)] + (h-lo)*(s[int(hi)]-s[int(lo)])
}

func Median(xs []float64) float64 { return Quantile(xs, 0.5) }

func Mean(xs []float64) float64 {
	if len(xs) == 0 {
		return math.NaN()
	}
	t := 0.0
	for _, x := range xs {
		t += x
	}
	return t / float64(len(xs))
}

// SD is the sample standard deviation (n-1).
func SD(xs []float64) float64 {
	if len(xs) < 2 {
		return math.NaN()
	}
	m := Mean(xs)
	t := 0.0
	for _, x := range xs {
		t += (x - m) * (x - m)
	}
	return math.Sqrt(t / float64(len(xs)-1))
}

// CV is the coefficient of variation with the sample SD.
func CV(xs []float64) float64 { return SD(xs) / Mean(xs) }

func Max(xs []float64) float64 {
	m := math.Inf(-1)
	for _, x := range xs {
		m = math.Max(m, x)
	}
	return m
}

func Min(xs []float64) float64 {
	m := math.Inf(1)
	for _, x := range xs {
		m = math.Min(m, x)
	}
	return m
}

// MedianCI is the distribution-free 95% CI of the median from order
// statistics: ranks n/2 ∓ 1.96·√n/2 (normal approximation to the binomial).
func MedianCI(xs []float64) (lo, hi float64) {
	n := len(xs)
	if n == 0 {
		return math.NaN(), math.NaN()
	}
	s := sorted(xs)
	half := 1.959964 * math.Sqrt(float64(n)) / 2
	j := int(math.Floor(float64(n)/2 - half))
	k := int(math.Ceil(float64(n)/2+half)) - 1
	if j < 0 {
		j = 0
	}
	if k > n-1 {
		k = n - 1
	}
	return s[j], s[k]
}

// Wilson returns the Wilson score 95% interval for k successes out of n.
func Wilson(k, n int) (lo, hi float64) {
	if n == 0 {
		return math.NaN(), math.NaN()
	}
	const z = 1.959964
	p := float64(k) / float64(n)
	nn := float64(n)
	den := 1 + z*z/nn
	center := (p + z*z/(2*nn)) / den
	half := z * math.Sqrt(p*(1-p)/nn+z*z/(4*nn*nn)) / den
	return math.Max(0, center-half), math.Min(1, center+half)
}

// Ratio formats an acceptance rate as `k/n (xx.x%) [lo–hi]` with Wilson CI.
func Ratio(k, n int) string {
	if n == 0 {
		return "0/0"
	}
	lo, hi := Wilson(k, n)
	return fmt.Sprintf("%d/%d (%.1f%%) [%.1f–%.1f%%]", k, n, 100*float64(k)/float64(n), 100*lo, 100*hi)
}

// Ms formats a latency in ms with 1 decimal (3 decimals below 1 ms, so
// sub-millisecond handler times stay readable).
func Ms(x float64) string {
	if math.IsNaN(x) {
		return "–"
	}
	if math.Abs(x) < 1 {
		return fmt.Sprintf("%.3f", x)
	}
	return fmt.Sprintf("%.1f", x)
}

// MedCI formats `median [lo–hi]`.
func MedCI(xs []float64) string {
	if len(xs) == 0 {
		return "–"
	}
	lo, hi := MedianCI(xs)
	return fmt.Sprintf("%s [%s–%s]", Ms(Median(xs)), Ms(lo), Ms(hi))
}

func Pct(x float64) string {
	if math.IsNaN(x) {
		return "–"
	}
	return fmt.Sprintf("%.1f%%", x)
}

func S1(x float64) string {
	if math.IsNaN(x) {
		return "–"
	}
	return fmt.Sprintf("%.1f", x)
}
