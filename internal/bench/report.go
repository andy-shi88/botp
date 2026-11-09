package bench

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Table is a markdown table builder.
type Table struct {
	Head []string
	Rows [][]string
}

func NewTable(head ...string) *Table { return &Table{Head: head} }

func (t *Table) Add(cells ...string) { t.Rows = append(t.Rows, cells) }

func (t *Table) String() string {
	var b strings.Builder
	b.WriteString("| " + strings.Join(t.Head, " | ") + " |\n")
	sep := make([]string, len(t.Head))
	for i := range sep {
		sep[i] = "---"
	}
	b.WriteString("|" + strings.Join(sep, "|") + "|\n")
	for _, r := range t.Rows {
		b.WriteString("| " + strings.Join(r, " | ") + " |\n")
	}
	return b.String()
}

// Report accumulates summary.md.
type Report struct {
	b strings.Builder
}

// Header is the fixed summary.md header (to-run.md, "Struktur umum").
type Header struct {
	Title      string
	RunIDs     []string
	Date       time.Time
	Commit     string
	W          string
	C          string
	Chain      string
	Conclusion string
}

func (r *Report) Header(h Header) {
	fmt.Fprintf(&r.b, "# %s\n\n", h.Title)
	t := NewTable("Field", "Value")
	t.Add("ID run", strings.Join(h.RunIDs, ", "))
	t.Add("Tanggal", h.Date.UTC().Format("2006-01-02 15:04 UTC"))
	t.Add("Commit testbed", h.Commit)
	t.Add("w", h.W)
	t.Add("c", h.C)
	t.Add("Chain", h.Chain)
	t.Add("Kesimpulan", h.Conclusion)
	r.b.WriteString(t.String())
	r.b.WriteString("\n")
}

func (r *Report) H2(s string)               { fmt.Fprintf(&r.b, "## %s\n\n", s) }
func (r *Report) P(format string, a ...any) { fmt.Fprintf(&r.b, format+"\n\n", a...) }
func (r *Report) Table(t *Table)            { r.b.WriteString(t.String() + "\n") }

func (r *Report) WriteFile(path string) error {
	return os.WriteFile(path, []byte(r.b.String()), 0o644)
}

// EnvValue reads `| key | value |` from env.md (written by `wbotp-bench env`).
func EnvValue(dir, key string) string {
	data, err := os.ReadFile(filepath.Join(dir, "env.md"))
	if err != nil {
		return "?"
	}
	for _, line := range strings.Split(string(data), "\n") {
		cells := strings.Split(line, "|")
		if len(cells) >= 3 && strings.TrimSpace(cells[1]) == key {
			return strings.TrimSpace(cells[2])
		}
	}
	return "?"
}

// RunIDs returns the distinct run_id values in order of appearance.
func RunIDs(rs []Record) []string {
	seen := map[string]bool{}
	var out []string
	for _, r := range rs {
		id := r["run_id"]
		if id != "" && !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	return out
}

// FirstTS returns the earliest ts in the records (or now).
func FirstTS(rs []Record) time.Time {
	var t time.Time
	for _, r := range rs {
		rt := r.T("ts")
		if !rt.IsZero() && (t.IsZero() || rt.Before(t)) {
			t = rt
		}
	}
	if t.IsZero() {
		return time.Now()
	}
	return t
}

// UpsertAutoBlock replaces (or appends) a generated block in notes.md between
// <!-- auto:key --> markers, leaving the hand-written notes untouched.
func UpsertAutoBlock(path, key, content string) error {
	data, _ := os.ReadFile(path)
	s := string(data)
	start := "<!-- auto:" + key + " -->"
	end := "<!-- /auto:" + key + " -->"
	block := start + "\n" + strings.TrimRight(content, "\n") + "\n" + end
	if i := strings.Index(s, start); i >= 0 {
		if j := strings.Index(s[i:], end); j >= 0 {
			s = s[:i] + block + s[i+j+len(end):]
			return os.WriteFile(path, []byte(s), 0o644)
		}
	}
	if s != "" && !strings.HasSuffix(s, "\n") {
		s += "\n"
	}
	s += "\n" + block + "\n"
	return os.WriteFile(path, []byte(s), 0o644)
}

// CPUByPhase summarises cpu.csv per (phase, container) using phases.csv.
func CPUByPhase(dir string) (*Table, error) {
	cpu, err := ReadCSV(filepath.Join(dir, "cpu.csv"))
	if err != nil {
		return nil, err
	}
	phases, err := ReadCSV(filepath.Join(dir, "phases.csv"))
	if err != nil {
		return nil, err
	}
	// Phases with the same name (e.g. one per repetition) are merged, so the
	// cooldowns between repetitions are excluded.
	windows := map[string][][2]time.Time{}
	var names []string
	for _, ph := range phases {
		if _, ok := windows[ph["phase"]]; !ok {
			names = append(names, ph["phase"])
		}
		windows[ph["phase"]] = append(windows[ph["phase"]], [2]time.Time{ph.T("start"), ph.T("end")})
	}
	t := NewTable("Fase", "Container", "Metode sampling", "n sampel", "CPU rata-rata", "CPU p95", "Memori maks (MB)")
	for _, phase := range names {
		by := map[string][]Record{}
		var order []string
		for _, c := range cpu {
			ts := c.T("ts")
			inside := false
			for _, w := range windows[phase] {
				if !ts.Before(w[0]) && !ts.After(w[1]) {
					inside = true
					break
				}
			}
			if !inside {
				continue
			}
			name := c["container"]
			if _, ok := by[name]; !ok {
				order = append(order, name)
			}
			by[name] = append(by[name], c)
		}
		for _, name := range order {
			rs := by[name]
			cp := Floats(rs, "cpu_pct")
			t.Add(phase, name, "Docker Engine stats API, ±1 s", fmt.Sprint(len(rs)),
				Pct(Mean(cp)), Pct(Quantile(cp, 0.95)), S1(Max(Floats(rs, "mem_mb"))))
		}
	}
	return t, nil
}
