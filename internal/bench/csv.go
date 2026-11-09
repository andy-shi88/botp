package bench

import (
	"encoding/csv"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

// CommonColumns is the shared raw.csv prefix (to-run.md, "Aturan umum").
var CommonColumns = []string{"run_id", "rep", "iter", "op", "chain", "node", "outcome", "reason", "latency_ms", "ts"}

// Outcome values. accept/reject are for verification; ok/fail for operations
// that do not go through /verify (code generation, refreshes).
const (
	Accept = "accept"
	Reject = "reject"
	OK     = "ok"
	Fail   = "fail"
)

// Row is one raw.csv line. Extra holds the experiment-specific columns.
type Row struct {
	RunID     string
	Rep       int
	Iter      int
	Op        string
	Chain     string
	Node      string
	Outcome   string
	Reason    string
	LatencyMs float64
	TS        time.Time
	Extra     map[string]any
}

// TS formats a time as ISO 8601 UTC with milliseconds.
func TS(t time.Time) string { return t.UTC().Format("2006-01-02T15:04:05.000Z") }

func ParseTS(s string) (time.Time, error) { return time.Parse(time.RFC3339Nano, s) }

func fmtAny(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	case float64:
		return strconv.FormatFloat(x, 'f', 3, 64)
	case bool:
		if x {
			return "1"
		}
		return "0"
	case time.Time:
		return TS(x)
	default:
		return fmt.Sprint(x)
	}
}

// CSVWriter is a mutex-guarded CSV writer that appends to an existing file with
// the same header, so several runs (e.g. R5 scenarios) can share one file.
type CSVWriter struct {
	mu   sync.Mutex
	f    *os.File
	w    *csv.Writer
	cols []string
}

func OpenCSV(path string, cols []string) (*CSVWriter, error) {
	if old, err := os.Open(path); err == nil {
		hdr, herr := csv.NewReader(old).Read()
		old.Close()
		if herr == nil && strings.Join(hdr, ",") != strings.Join(cols, ",") {
			return nil, fmt.Errorf("%s exists with a different header", path)
		}
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return nil, err
	}
	st, _ := f.Stat()
	w := csv.NewWriter(f)
	if st.Size() == 0 {
		if err := w.Write(cols); err != nil {
			f.Close()
			return nil, err
		}
	}
	return &CSVWriter{f: f, w: w, cols: cols}, nil
}

// WriteMap writes a row from column name → value.
func (c *CSVWriter) WriteMap(m map[string]any) error {
	rec := make([]string, len(c.cols))
	for i, col := range c.cols {
		rec[i] = fmtAny(m[col])
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.w.Write(rec)
}

func (c *CSVWriter) Flush() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.w.Flush()
	return c.w.Error()
}

func (c *CSVWriter) Close() error {
	if err := c.Flush(); err != nil {
		return err
	}
	return c.f.Close()
}

// RawWriter writes raw.csv: CommonColumns followed by the experiment's extras.
type RawWriter struct {
	*CSVWriter
	extra []string
}

func OpenRaw(path string, extra []string) (*RawWriter, error) {
	cols := append(append([]string{}, CommonColumns...), extra...)
	w, err := OpenCSV(path, cols)
	if err != nil {
		return nil, err
	}
	return &RawWriter{CSVWriter: w, extra: extra}, nil
}

func (r *RawWriter) Write(row Row) {
	m := map[string]any{
		"run_id": row.RunID, "rep": row.Rep, "iter": row.Iter, "op": row.Op,
		"chain": row.Chain, "node": row.Node, "outcome": row.Outcome,
		"reason": row.Reason, "latency_ms": row.LatencyMs, "ts": row.TS,
	}
	for k, v := range row.Extra {
		m[k] = v
	}
	if err := r.WriteMap(m); err != nil {
		fmt.Fprintf(os.Stderr, "write raw row: %v\n", err)
	}
}

// Record is a parsed CSV row with typed accessors.
type Record map[string]string

func (r Record) S(k string) string { return r[k] }

func (r Record) F(k string) float64 {
	v, err := strconv.ParseFloat(r[k], 64)
	if err != nil {
		return 0
	}
	return v
}

func (r Record) I(k string) int {
	v, _ := strconv.Atoi(r[k])
	return v
}

func (r Record) B(k string) bool { return r[k] == "1" || r[k] == "true" }

func (r Record) T(k string) time.Time {
	t, _ := ParseTS(r[k])
	return t
}

// ReadCSV reads a whole CSV file into records keyed by header.
func ReadCSV(path string) ([]Record, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	rd := csv.NewReader(f)
	rd.FieldsPerRecord = -1
	hdr, err := rd.Read()
	if err != nil {
		if err == io.EOF {
			return nil, nil
		}
		return nil, err
	}
	var out []Record
	for {
		rec, err := rd.Read()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
		r := make(Record, len(hdr))
		for i, h := range hdr {
			if i < len(rec) {
				r[h] = rec[i]
			}
		}
		out = append(out, r)
	}
	return out, nil
}

// Filter returns the records for which keep is true.
func Filter(rs []Record, keep func(Record) bool) []Record {
	var out []Record
	for _, r := range rs {
		if keep(r) {
			out = append(out, r)
		}
	}
	return out
}

// Floats extracts a numeric column.
func Floats(rs []Record, col string) []float64 {
	out := make([]float64, 0, len(rs))
	for _, r := range rs {
		out = append(out, r.F(col))
	}
	return out
}

// CountAccept counts rows with outcome=accept (or ok).
func CountAccept(rs []Record) int {
	n := 0
	for _, r := range rs {
		if r["outcome"] == Accept || r["outcome"] == OK {
			n++
		}
	}
	return n
}

// Phases records named time windows (phases.csv) so CPU samples can be split.
type Phases struct{ w *CSVWriter }

func OpenPhases(path string) (*Phases, error) {
	w, err := OpenCSV(path, []string{"run_id", "phase", "start", "end"})
	if err != nil {
		return nil, err
	}
	return &Phases{w: w}, nil
}

func (p *Phases) Add(runID, phase string, start, end time.Time) {
	_ = p.w.WriteMap(map[string]any{"run_id": runID, "phase": phase, "start": start, "end": end})
	_ = p.w.Flush()
}

func (p *Phases) Close() error { return p.w.Close() }
