package bench

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"time"
)

// Docker is a tiny Docker Engine API client over the unix socket, used to
// sample container CPU/memory and to stop/start the light node (R5).
type Docker struct {
	http *http.Client
}

func NewDocker(socket string) *Docker {
	if socket == "" {
		socket = "/var/run/docker.sock"
	}
	tr := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", socket)
		},
	}
	return &Docker{http: &http.Client{Transport: tr}}
}

func (d *Docker) post(ctx context.Context, path string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://docker"+path, nil)
	if err != nil {
		return err
	}
	resp, err := d.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	// 304: already stopped / already started.
	if resp.StatusCode >= 300 && resp.StatusCode != http.StatusNotModified {
		return fmt.Errorf("docker %s: HTTP %d: %s", path, resp.StatusCode, body)
	}
	return nil
}

func (d *Docker) Stop(ctx context.Context, name string) error {
	return d.post(ctx, "/containers/"+name+"/stop?t=5")
}

// Kill sends SIGKILL (no graceful shutdown), as in a crash.
func (d *Docker) Kill(ctx context.Context, name string) error {
	return d.post(ctx, "/containers/"+name+"/kill")
}

func (d *Docker) Start(ctx context.Context, name string) error {
	return d.post(ctx, "/containers/"+name+"/start")
}

// Healthy reports whether the container's healthcheck says healthy (or it is
// running without a healthcheck).
func (d *Docker) Healthy(ctx context.Context, name string) bool {
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "http://docker/containers/"+name+"/json", nil)
	resp, err := d.http.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	var info struct {
		State struct {
			Running bool
			Health  *struct{ Status string }
		}
	}
	if json.NewDecoder(resp.Body).Decode(&info) != nil || !info.State.Running {
		return false
	}
	return info.State.Health == nil || info.State.Health.Status == "healthy"
}

// CPUUsage returns the container's cumulative CPU time in nanoseconds (cgroup
// usage). Two readings around a phase give its exact CPU share, however short
// the phase is.
func (d *Docker) CPUUsage(ctx context.Context, name string) (uint64, error) {
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "http://docker/containers/"+name+"/stats?stream=false&one-shot=true", nil)
	resp, err := d.http.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return 0, fmt.Errorf("docker stats %s: HTTP %d", name, resp.StatusCode)
	}
	var s dockerStats
	if err := json.NewDecoder(resp.Body).Decode(&s); err != nil {
		return 0, err
	}
	return s.CPUStats.CPUUsage.TotalUsage, nil
}

// CPUMeter records per-phase CPU usage of a set of containers into
// cpu_phase.csv (run_id, phase, rep, container, cpu_s, wall_s, cpu_pct).
type CPUMeter struct {
	d     *Docker
	names []string
	w     *CSVWriter
}

func NewCPUMeter(path string, names []string) (*CPUMeter, error) {
	w, err := OpenCSV(path, []string{"run_id", "phase", "rep", "container", "cpu_s", "wall_s", "cpu_pct"})
	if err != nil {
		return nil, err
	}
	return &CPUMeter{d: NewDocker(""), names: names, w: w}, nil
}

// Start snapshots usage; call the returned func at the end of the phase.
func (m *CPUMeter) Start(ctx context.Context, runID, phase string, rep int) func() {
	if m == nil {
		return func() {}
	}
	before := map[string]uint64{}
	for _, n := range m.names {
		if u, err := m.d.CPUUsage(ctx, n); err == nil {
			before[n] = u
		}
	}
	t0 := time.Now()
	return func() {
		wall := time.Since(t0).Seconds()
		for _, n := range m.names {
			b, ok := before[n]
			if !ok {
				continue
			}
			u, err := m.d.CPUUsage(ctx, n)
			if err != nil {
				continue
			}
			cpu := float64(u-b) / 1e9
			_ = m.w.WriteMap(map[string]any{"run_id": runID, "phase": phase, "rep": rep, "container": n,
				"cpu_s": cpu, "wall_s": wall, "cpu_pct": 100 * cpu / wall})
		}
		_ = m.w.Flush()
	}
}

func (m *CPUMeter) Close() error {
	if m == nil {
		return nil
	}
	return m.w.Close()
}

// CPUPhaseTable summarises cpu_phase.csv: Σcpu/Σwall per (phase, container).
func CPUPhaseTable(path string) (*Table, error) {
	rs, err := ReadCSV(path)
	if err != nil {
		return nil, err
	}
	type key struct{ phase, c string }
	cpu, wall := map[key]float64{}, map[key]float64{}
	reps := map[key][]float64{}
	var order []key
	for _, r := range rs {
		k := key{r["phase"], r["container"]}
		if _, ok := cpu[k]; !ok {
			order = append(order, k)
		}
		cpu[k] += r.F("cpu_s")
		wall[k] += r.F("wall_s")
		reps[k] = append(reps[k], r.F("cpu_pct"))
	}
	t := NewTable("Fase", "Container", "Metode", "Repetisi", "CPU (Σcpu/Σwall)", "CPU per repetisi min–maks", "Durasi total (s)")
	for _, k := range order {
		t.Add(k.phase, k.c, "delta cgroup (Docker API) awal–akhir fase", fmt.Sprint(len(reps[k])),
			Pct(100*cpu[k]/wall[k]), Pct(Min(reps[k]))+"–"+Pct(Max(reps[k])), fmt.Sprintf("%.2f", wall[k]))
	}
	return t, nil
}

type dockerStats struct {
	Read     time.Time `json:"read"`
	CPUStats struct {
		CPUUsage struct {
			TotalUsage uint64 `json:"total_usage"`
		} `json:"cpu_usage"`
		SystemUsage uint64 `json:"system_cpu_usage"`
		OnlineCPUs  uint64 `json:"online_cpus"`
	} `json:"cpu_stats"`
	PreCPUStats struct {
		CPUUsage struct {
			TotalUsage uint64 `json:"total_usage"`
		} `json:"cpu_usage"`
		SystemUsage uint64 `json:"system_cpu_usage"`
	} `json:"precpu_stats"`
	MemoryStats struct {
		Usage uint64            `json:"usage"`
		Stats map[string]uint64 `json:"stats"`
	} `json:"memory_stats"`
}

// Sample is one CPU/memory reading, computed the same way `docker stats` does.
type Sample struct {
	TS        time.Time
	Container string
	CPUPct    float64
	MemMB     float64
}

// StreamStats streams ~1 s samples for one container until ctx is done,
// reconnecting while the container is stopped (R5 stops the light node).
func (d *Docker) StreamStats(ctx context.Context, name string, out chan<- Sample) {
	for ctx.Err() == nil {
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "http://docker/containers/"+name+"/stats?stream=true", nil)
		resp, err := d.http.Do(req)
		if err != nil || resp.StatusCode != http.StatusOK {
			if resp != nil {
				resp.Body.Close()
			}
			select {
			case <-time.After(2 * time.Second):
			case <-ctx.Done():
			}
			continue
		}
		sc := bufio.NewScanner(resp.Body)
		sc.Buffer(make([]byte, 1<<20), 1<<20)
		for sc.Scan() {
			var s dockerStats
			if json.Unmarshal(sc.Bytes(), &s) != nil {
				continue
			}
			cpuDelta := float64(s.CPUStats.CPUUsage.TotalUsage) - float64(s.PreCPUStats.CPUUsage.TotalUsage)
			sysDelta := float64(s.CPUStats.SystemUsage) - float64(s.PreCPUStats.SystemUsage)
			if sysDelta <= 0 || s.PreCPUStats.SystemUsage == 0 {
				continue
			}
			online := float64(s.CPUStats.OnlineCPUs)
			if online == 0 {
				online = 1
			}
			mem := float64(s.MemoryStats.Usage)
			if v, ok := s.MemoryStats.Stats["inactive_file"]; ok && float64(v) < mem {
				mem -= float64(v)
			} else if v, ok := s.MemoryStats.Stats["total_inactive_file"]; ok && float64(v) < mem {
				mem -= float64(v)
			}
			select {
			case out <- Sample{TS: time.Now(), Container: name, CPUPct: cpuDelta / sysDelta * online * 100, MemMB: mem / (1 << 20)}:
			case <-ctx.Done():
			}
		}
		resp.Body.Close()
	}
}
