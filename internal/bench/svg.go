package bench

import (
	"fmt"
	"math"
	"os"
	"sort"
	"strings"
)

// Minimal SVG charts for the figures named in to-run.md. They are meant to be
// read next to summary.md, not to be camera-ready.

const (
	svgW, svgH             = 720.0, 420.0
	padL, padR, padT, padB = 70.0, 160.0, 40.0, 50.0
	plotW                  = svgW - padL - padR
	plotH                  = svgH - padT - padB
)

var palette = []string{"#2563eb", "#dc2626", "#16a34a", "#9333ea", "#ea580c", "#0891b2", "#4b5563", "#ca8a04", "#db2777", "#65a30d"}

type Point struct {
	X, Y, Lo, Hi float64 // Lo/Hi optional error bar (NaN to omit)
	Color        string  // scatter only
}

type Series struct {
	Name   string
	Points []Point
}

type Chart struct {
	Title, XLabel, YLabel string
	Series                []Series
	VLines                []VLine
	YMin, YMax            *float64
	LogY                  bool
	Lines                 bool // connect points
}

type VLine struct {
	X     float64
	Label string
	Color string
}

func niceTicks(lo, hi float64, n int) []float64 {
	if hi <= lo {
		hi = lo + 1
	}
	raw := (hi - lo) / float64(n)
	mag := math.Pow(10, math.Floor(math.Log10(raw)))
	step := mag
	for _, m := range []float64{1, 2, 5, 10} {
		if raw <= m*mag {
			step = m * mag
			break
		}
	}
	var out []float64
	for v := math.Ceil(lo/step) * step; v <= hi+step*1e-9; v += step {
		out = append(out, v)
	}
	return out
}

func fmtTick(v float64) string {
	if v == math.Trunc(v) && math.Abs(v) < 1e7 {
		return fmt.Sprintf("%.0f", v)
	}
	return fmt.Sprintf("%.2g", v)
}

func (c *Chart) bounds() (x0, x1, y0, y1 float64) {
	x0, x1, y0, y1 = math.Inf(1), math.Inf(-1), math.Inf(1), math.Inf(-1)
	for _, s := range c.Series {
		for _, p := range s.Points {
			x0, x1 = math.Min(x0, p.X), math.Max(x1, p.X)
			y0, y1 = math.Min(y0, p.Y), math.Max(y1, p.Y)
			if !math.IsNaN(p.Lo) {
				y0 = math.Min(y0, p.Lo)
			}
			if !math.IsNaN(p.Hi) {
				y1 = math.Max(y1, p.Hi)
			}
		}
	}
	for _, v := range c.VLines {
		x0, x1 = math.Min(x0, v.X), math.Max(x1, v.X)
	}
	if math.IsInf(x0, 0) {
		x0, x1, y0, y1 = 0, 1, 0, 1
	}
	if x1 == x0 {
		x0, x1 = x0-1, x1+1
	}
	if c.YMin != nil {
		y0 = *c.YMin
	}
	if c.YMax != nil {
		y1 = *c.YMax
	}
	if y1 == y0 {
		y1 = y0 + 1
	}
	return
}

// WriteSVG renders a line/scatter chart.
func (c *Chart) WriteSVG(path string) error {
	x0, x1, y0, y1 := c.bounds()
	ty := func(v float64) float64 { return v }
	if c.LogY {
		if y0 <= 0 {
			y0 = 0.01
		}
		ty = func(v float64) float64 { return math.Log10(math.Max(v, 1e-9)) }
	}
	ly0, ly1 := ty(y0), ty(y1)
	px := func(x float64) float64 { return padL + (x-x0)/(x1-x0)*plotW }
	py := func(y float64) float64 { return padT + plotH - (ty(y)-ly0)/(ly1-ly0)*plotH }

	var b strings.Builder
	fmt.Fprintf(&b, `<svg xmlns="http://www.w3.org/2000/svg" width="%.0f" height="%.0f" font-family="sans-serif" font-size="12">`, svgW, svgH)
	b.WriteString(`<rect width="100%" height="100%" fill="white"/>`)
	fmt.Fprintf(&b, `<text x="%.0f" y="22" font-size="15" font-weight="bold">%s</text>`, padL, esc(c.Title))
	// axes and ticks
	for _, t := range niceTicks(x0, x1, 8) {
		fmt.Fprintf(&b, `<line x1="%.1f" y1="%.1f" x2="%.1f" y2="%.1f" stroke="#e5e7eb"/>`, px(t), padT, px(t), padT+plotH)
		fmt.Fprintf(&b, `<text x="%.1f" y="%.1f" text-anchor="middle">%s</text>`, px(t), padT+plotH+16, fmtTick(t))
	}
	var yt []float64
	if c.LogY {
		for e := math.Floor(ly0); e <= math.Ceil(ly1); e++ {
			yt = append(yt, math.Pow(10, e))
		}
	} else {
		yt = niceTicks(y0, y1, 6)
	}
	for _, t := range yt {
		if ty(t) < ly0-1e-9 || ty(t) > ly1+1e-9 {
			continue
		}
		fmt.Fprintf(&b, `<line x1="%.1f" y1="%.1f" x2="%.1f" y2="%.1f" stroke="#e5e7eb"/>`, padL, py(t), padL+plotW, py(t))
		fmt.Fprintf(&b, `<text x="%.1f" y="%.1f" text-anchor="end">%s</text>`, padL-6, py(t)+4, fmtTick(t))
	}
	fmt.Fprintf(&b, `<rect x="%.0f" y="%.0f" width="%.0f" height="%.0f" fill="none" stroke="#111"/>`, padL, padT, plotW, plotH)
	fmt.Fprintf(&b, `<text x="%.1f" y="%.1f" text-anchor="middle">%s</text>`, padL+plotW/2, svgH-10, esc(c.XLabel))
	fmt.Fprintf(&b, `<text transform="translate(16 %.1f) rotate(-90)" text-anchor="middle">%s</text>`, padT+plotH/2, esc(c.YLabel))

	for _, v := range c.VLines {
		col := v.Color
		if col == "" {
			col = "#111"
		}
		fmt.Fprintf(&b, `<line x1="%.1f" y1="%.0f" x2="%.1f" y2="%.0f" stroke="%s" stroke-dasharray="4 3"/>`, px(v.X), padT, px(v.X), padT+plotH, col)
		fmt.Fprintf(&b, `<text x="%.1f" y="%.0f" fill="%s">%s</text>`, px(v.X)+3, padT+12, col, esc(v.Label))
	}

	for i, s := range c.Series {
		col := palette[i%len(palette)]
		pts := append([]Point{}, s.Points...)
		sort.Slice(pts, func(a, b int) bool { return pts[a].X < pts[b].X })
		if c.Lines && len(pts) > 1 {
			var d []string
			for _, p := range pts {
				d = append(d, fmt.Sprintf("%.1f,%.1f", px(p.X), py(p.Y)))
			}
			fmt.Fprintf(&b, `<polyline fill="none" stroke="%s" stroke-width="2" points="%s"/>`, col, strings.Join(d, " "))
		}
		for _, p := range pts {
			pc := col
			if p.Color != "" {
				pc = p.Color
			}
			if !math.IsNaN(p.Lo) && !math.IsNaN(p.Hi) {
				fmt.Fprintf(&b, `<line x1="%.1f" y1="%.1f" x2="%.1f" y2="%.1f" stroke="%s"/>`, px(p.X), py(p.Lo), px(p.X), py(p.Hi), pc)
			}
			fmt.Fprintf(&b, `<circle cx="%.1f" cy="%.1f" r="3" fill="%s"/>`, px(p.X), py(p.Y), pc)
		}
		if s.Name != "" {
			ly := padT + 14 + float64(i)*18
			fmt.Fprintf(&b, `<rect x="%.0f" y="%.0f" width="12" height="12" fill="%s"/>`, padL+plotW+12, ly-10, col)
			fmt.Fprintf(&b, `<text x="%.0f" y="%.0f">%s</text>`, padL+plotW+30, ly, esc(s.Name))
		}
	}
	b.WriteString(`</svg>`)
	return os.WriteFile(path, []byte(b.String()), 0o644)
}

// Histogram renders bars of counts over fixed-width bins.
func Histogram(path, title, xlabel string, xs []float64, bin float64) error {
	if len(xs) == 0 {
		return nil
	}
	lo := math.Floor(Min(xs)/bin) * bin
	hi := math.Ceil(Max(xs)/bin)*bin + bin
	n := int((hi - lo) / bin)
	counts := make([]int, n)
	for _, x := range xs {
		i := int((x - lo) / bin)
		if i >= n {
			i = n - 1
		}
		counts[i]++
	}
	maxC := 0
	for _, c := range counts {
		if c > maxC {
			maxC = c
		}
	}
	px := func(x float64) float64 { return padL + (x-lo)/(hi-lo)*plotW }
	py := func(y float64) float64 { return padT + plotH - y/float64(maxC)*plotH }
	var b strings.Builder
	fmt.Fprintf(&b, `<svg xmlns="http://www.w3.org/2000/svg" width="%.0f" height="%.0f" font-family="sans-serif" font-size="12">`, svgW, svgH)
	b.WriteString(`<rect width="100%" height="100%" fill="white"/>`)
	fmt.Fprintf(&b, `<text x="%.0f" y="22" font-size="15" font-weight="bold">%s</text>`, padL, esc(title))
	for i, c := range counts {
		x := lo + float64(i)*bin
		fmt.Fprintf(&b, `<rect x="%.1f" y="%.1f" width="%.1f" height="%.1f" fill="#2563eb" stroke="white"/>`, px(x), py(float64(c)), px(x+bin)-px(x), padT+plotH-py(float64(c)))
	}
	for _, t := range niceTicks(lo, hi, 10) {
		fmt.Fprintf(&b, `<text x="%.1f" y="%.1f" text-anchor="middle">%s</text>`, px(t), padT+plotH+16, fmtTick(t))
	}
	for _, t := range niceTicks(0, float64(maxC), 5) {
		fmt.Fprintf(&b, `<text x="%.1f" y="%.1f" text-anchor="end">%s</text>`, padL-6, py(t)+4, fmtTick(t))
	}
	fmt.Fprintf(&b, `<rect x="%.0f" y="%.0f" width="%.0f" height="%.0f" fill="none" stroke="#111"/>`, padL, padT, plotW, plotH)
	fmt.Fprintf(&b, `<text x="%.1f" y="%.1f" text-anchor="middle">%s</text>`, padL+plotW/2, svgH-10, esc(xlabel))
	fmt.Fprintf(&b, `<text transform="translate(16 %.1f) rotate(-90)" text-anchor="middle">jumlah</text>`, padT+plotH/2)
	b.WriteString(`</svg>`)
	return os.WriteFile(path, []byte(b.String()), 0o644)
}

// BoxPlot renders one box (Q1–Q3, median, whiskers at p5–p95) per group.
func BoxPlot(path, title, ylabel string, names []string, groups [][]float64) error {
	all := []float64{}
	for _, g := range groups {
		all = append(all, g...)
	}
	if len(all) == 0 {
		return nil
	}
	y0, y1 := math.Max(Quantile(all, 0.0), 0.01), Quantile(all, 1.0)
	ly0, ly1 := math.Log10(y0), math.Log10(y1)
	if ly1 == ly0 {
		ly1 = ly0 + 1
	}
	py := func(y float64) float64 {
		return padT + plotH - (math.Log10(math.Max(y, y0))-ly0)/(ly1-ly0)*plotH
	}
	bw := plotW / float64(len(groups))
	h := svgH + 80
	var b strings.Builder
	fmt.Fprintf(&b, `<svg xmlns="http://www.w3.org/2000/svg" width="%.0f" height="%.0f" font-family="sans-serif" font-size="11">`, svgW, h)
	b.WriteString(`<rect width="100%" height="100%" fill="white"/>`)
	fmt.Fprintf(&b, `<text x="%.0f" y="22" font-size="15" font-weight="bold">%s</text>`, padL, esc(title))
	for e := math.Floor(ly0); e <= math.Ceil(ly1); e++ {
		for _, m := range []float64{1, 2, 5} {
			v := m * math.Pow(10, e)
			if math.Log10(v) < ly0 || math.Log10(v) > ly1 {
				continue
			}
			fmt.Fprintf(&b, `<line x1="%.0f" y1="%.1f" x2="%.0f" y2="%.1f" stroke="#e5e7eb"/>`, padL, py(v), padL+plotW, py(v))
			fmt.Fprintf(&b, `<text x="%.0f" y="%.1f" text-anchor="end">%s</text>`, padL-6, py(v)+4, fmtTick(v))
		}
	}
	for i, g := range groups {
		if len(g) == 0 {
			continue
		}
		cx := padL + bw*(float64(i)+0.5)
		q1, q2, q3 := Quantile(g, 0.25), Quantile(g, 0.5), Quantile(g, 0.75)
		p5, p95 := Quantile(g, 0.05), Quantile(g, 0.95)
		w := bw * 0.5
		fmt.Fprintf(&b, `<line x1="%.1f" y1="%.1f" x2="%.1f" y2="%.1f" stroke="#111"/>`, cx, py(p5), cx, py(p95))
		fmt.Fprintf(&b, `<rect x="%.1f" y="%.1f" width="%.1f" height="%.1f" fill="#bfdbfe" stroke="#111"/>`, cx-w/2, py(q3), w, math.Max(py(q1)-py(q3), 1))
		fmt.Fprintf(&b, `<line x1="%.1f" y1="%.1f" x2="%.1f" y2="%.1f" stroke="#dc2626" stroke-width="2"/>`, cx-w/2, py(q2), cx+w/2, py(q2))
		fmt.Fprintf(&b, `<text transform="translate(%.1f %.1f) rotate(40)">%s</text>`, cx-4, padT+plotH+12, esc(names[i]))
	}
	fmt.Fprintf(&b, `<rect x="%.0f" y="%.0f" width="%.0f" height="%.0f" fill="none" stroke="#111"/>`, padL, padT, plotW, plotH)
	fmt.Fprintf(&b, `<text transform="translate(16 %.1f) rotate(-90)" text-anchor="middle">%s</text>`, padT+plotH/2, esc(ylabel))
	b.WriteString(`</svg>`)
	return os.WriteFile(path, []byte(b.String()), 0o644)
}

func esc(s string) string {
	r := strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;")
	return r.Replace(s)
}

// NaNPoint is a point without an error bar.
func NaNPoint(x, y float64) Point { return Point{X: x, Y: y, Lo: math.NaN(), Hi: math.NaN()} }
