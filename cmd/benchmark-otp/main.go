package main

import (
	"crypto/rand"
	"encoding/csv"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"os"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/rpc"

	"andy-shi88/botp/services"
)

// defaultNodes are 10 public Ethereum RPC endpoints used as "trusted nodes".
var defaultNodes = []string{
	"https://ethereum-rpc.publicnode.com",
	"https://eth.drpc.org",
	"https://eth-pokt.nodies.app",
	"https://eth-mainnet.public.blastapi.io",
	"https://mainnet.gateway.tenderly.co",
	"https://rpc.mevblocker.io",
	"https://eth.rpc.blxrbdn.com",
	"https://rpc.flashbots.net",
	"https://singapore.rpc.blxrbdn.com",
	"https://virginia.rpc.blxrbdn.com",
}

func randomSecret() (string, error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}

func medianMs(times []float64) float64 {
	if len(times) == 0 {
		return 0
	}
	sorted := make([]float64, len(times))
	copy(sorted, times)
	sort.Float64s(sorted)

	n := len(sorted)
	if n%2 == 1 {
		return sorted[n/2]
	}
	return (sorted[n/2-1] + sorted[n/2]) / 2
}

// otpsPerMinute converts the median generation latency (ms per OTP) into a
// sequential throughput expressed as OTPs generated per minute.
func otpsPerMinute(medianMs float64) float64 {
	if medianMs <= 0 {
		return 0
	}
	return 60000.0 / medianMs
}

func splitNodes(s string) []string {
	parts := strings.Split(s, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}

// --- resource sampling ---

// cpuSeconds returns cumulative process CPU time (user + system) in seconds.
func cpuSeconds() float64 {
	var ru syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &ru); err != nil {
		return 0
	}
	return float64(ru.Utime.Sec) + float64(ru.Utime.Usec)/1e6 +
		float64(ru.Stime.Sec) + float64(ru.Stime.Usec)/1e6
}

// readRSSBytes returns the process resident set size in bytes, reading
// /proc/self/status on Linux and falling back to the Go runtime's total
// obtained-from-OS bytes elsewhere.
func readRSSBytes() uint64 {
	if data, err := os.ReadFile("/proc/self/status"); err == nil {
		for _, line := range strings.Split(string(data), "\n") {
			if strings.HasPrefix(line, "VmRSS:") {
				fields := strings.Fields(line)
				if len(fields) >= 2 {
					if kb, err := strconv.ParseUint(fields[1], 10, 64); err == nil {
						return kb * 1024
					}
				}
			}
		}
	}
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	return ms.Sys
}

type resourceSampler struct {
	mu       sync.Mutex
	prevCPU  float64
	prevWall time.Time
	sumCPU   float64
	peakCPU  float64
	peakRSS  uint64
	samples  int
}

func newResourceSampler() *resourceSampler {
	return &resourceSampler{
		prevCPU:  cpuSeconds(),
		prevWall: time.Now(),
	}
}

func (s *resourceSampler) sample() {
	cpu := cpuSeconds()
	wall := time.Now()
	rss := readRSSBytes()

	s.mu.Lock()
	dwall := wall.Sub(s.prevWall).Seconds()
	dcpu := cpu - s.prevCPU
	if dwall > 0 && dcpu >= 0 {
		pct := dcpu / dwall * 100
		s.sumCPU += pct
		s.samples++
		if pct > s.peakCPU {
			s.peakCPU = pct
		}
	}
	s.prevCPU = cpu
	s.prevWall = wall
	if rss > s.peakRSS {
		s.peakRSS = rss
	}
	s.mu.Unlock()
}

func (s *resourceSampler) report() (avgCPU, peakCPU, peakRSSMB float64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	avg := 0.0
	if s.samples > 0 {
		avg = s.sumCPU / float64(s.samples)
	}
	return avg, s.peakCPU, float64(s.peakRSS) / (1024 * 1024)
}

// reset re-baselines the sampler's CPU/wall clock so a cooldown gap between
// repetitions is not counted as a huge low-CPU sample.
func (s *resourceSampler) reset() {
	s.mu.Lock()
	s.prevCPU = cpuSeconds()
	s.prevWall = time.Now()
	s.mu.Unlock()
}

// isTooManyRequests reports whether err is an HTTP 429 or a rate-limit style
// JSON-RPC error ("too many requests" / "rate limit").
func isTooManyRequests(err error) bool {
	if err == nil {
		return false
	}
	var httpErr rpc.HTTPError
	if errors.As(err, &httpErr) && httpErr.StatusCode == 429 {
		return true
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "429") ||
		strings.Contains(msg, "too many request") ||
		strings.Contains(msg, "rate limit")
}

// writeSummaryCSV writes one row per repetition plus an overall row, reporting
// median latency and derived throughput.
func writeSummaryCSV(path string, repMedians []float64, overallMedian float64) error {
	file, err := os.Create(path)
	if err != nil {
		return err
	}
	defer file.Close()

	w := csv.NewWriter(file)
	defer w.Flush()

	if err := w.Write([]string{"repetition", "median (ms)", "otp per minute"}); err != nil {
		return err
	}
	for i, m := range repMedians {
		if err := w.Write([]string{
			fmt.Sprintf("%d", i+1),
			fmt.Sprintf("%.3f", m),
			fmt.Sprintf("%.2f", otpsPerMinute(m)),
		}); err != nil {
			return err
		}
	}
	if err := w.Write([]string{
		"overall",
		fmt.Sprintf("%.3f", overallMedian),
		fmt.Sprintf("%.2f", otpsPerMinute(overallMedian)),
	}); err != nil {
		return err
	}
	return w.Error()
}

// writeResourcesCSV writes the overall resource metrics and rate-limit error
// count as a key/value CSV.
func writeResourcesCSV(path string, avgCPU, peakCPU, peakRSSMB float64, tooMany uint64) error {
	file, err := os.Create(path)
	if err != nil {
		return err
	}
	defer file.Close()

	w := csv.NewWriter(file)
	defer w.Flush()

	rows := [][]string{
		{"metric", "value"},
		{"cpu avg (%)", fmt.Sprintf("%.2f", avgCPU)},
		{"cpu peak (%)", fmt.Sprintf("%.2f", peakCPU)},
		{"memory peak (MB)", fmt.Sprintf("%.2f", peakRSSMB)},
		{"too many requests", fmt.Sprintf("%d", tooMany)},
	}
	for _, r := range rows {
		if err := w.Write(r); err != nil {
			return err
		}
	}
	return w.Error()
}

// generateOTP fetches the block at latest-offset and generates an OTP against
// one node. It starts at startIdx and, on failure, falls back to the next nodes
// round-robin so a single flaky node cannot abort the run. It returns the node
// that actually served the request. Rate-limit (429/too-many-requests) failures
// are counted into tooMany.
func generateOTP(clients []*ethclient.Client, nodes []string, startIdx int, offset int64, tooMany *atomic.Uint64) (string, int64, float64, error) {
	for attempt := 0; attempt < len(nodes); attempt++ {
		idx := (startIdx + attempt) % len(nodes)

		secret, err := randomSecret()
		if err != nil {
			return "", 0, 0, err
		}

		start := time.Now()
		blockHash, height, err := services.BlockHashFromLatestWithClient(clients[idx], offset)
		if err != nil {
			if isTooManyRequests(err) {
				tooMany.Add(1)
			}
			fmt.Fprintf(os.Stderr, "  node %s failed, trying next: %v\n", nodes[idx], err)
			continue
		}
		_ = services.HashToTOTP(blockHash, secret)

		return nodes[idx], height, float64(time.Since(start)) / float64(time.Millisecond), nil
	}
	return "", 0, 0, fmt.Errorf("all %d nodes failed", len(nodes))
}

func main() {
	nodesFlag := flag.String("nodes", strings.Join(defaultNodes, ","), "comma-separated list of Ethereum RPC node URLs")
	iterations := flag.Int("iterations", 110, "total iterations per repetition (including warmup)")
	warmup := flag.Int("warmup", 10, "leading iterations per repetition discarded as warmup")
	repetitions := flag.Int("repetitions", 10, "number of repetitions")
	offset := flag.Int64("offset", 3, "block offset from latest (latest - offset)")
	cooldown := flag.Duration("cooldown", 30*time.Second, "sleep between repetitions")
	out := flag.String("out", "otp_benchmark.csv", "output CSV path")
	flag.Parse()

	nodes := splitNodes(*nodesFlag)
	if len(nodes) == 0 {
		fmt.Fprintln(os.Stderr, "no nodes provided")
		os.Exit(1)
	}
	if *iterations <= 0 || *repetitions <= 0 || *warmup < 0 || *offset < 0 {
		fmt.Fprintln(os.Stderr, "iterations and repetitions must be > 0, warmup >= 0, offset >= 0")
		os.Exit(1)
	}
	if *warmup >= *iterations {
		fmt.Fprintln(os.Stderr, "warmup must be less than iterations")
		os.Exit(1)
	}

	fmt.Printf("nodes (%d):\n", len(nodes))
	for i, n := range nodes {
		fmt.Printf("  node-%d: %s\n", i+1, n)
	}

	clients := make([]*ethclient.Client, len(nodes))
	for i, n := range nodes {
		c, err := ethclient.Dial(n)
		if err != nil {
			fmt.Fprintf(os.Stderr, "failed to dial node-%d %s: %v\n", i+1, n, err)
			os.Exit(1)
		}
		clients[i] = c
	}
	defer func() {
		for _, c := range clients {
			if c != nil {
				c.Close()
			}
		}
	}()

	file, err := os.Create(*out)
	if err != nil {
		fmt.Fprintf(os.Stderr, "failed to create output: %v\n", err)
		os.Exit(1)
	}
	defer file.Close()

	w := csv.NewWriter(file)
	defer w.Flush()

	if err := w.Write([]string{"iteration", "node", "block height", "time taken (ms)"}); err != nil {
		fmt.Fprintf(os.Stderr, "failed to write header: %v\n", err)
		os.Exit(1)
	}

	measured := *iterations - *warmup
	var overall []float64
	var repMedians []float64

	tooMany := new(atomic.Uint64)
	sampler := newResourceSampler()
	sampling := new(atomic.Bool)
	sampling.Store(true)
	stopSampler := make(chan struct{})
	samplerDone := make(chan struct{})
	go func() {
		ticker := time.NewTicker(500 * time.Millisecond)
		defer ticker.Stop()
		defer close(samplerDone)
		for {
			select {
			case <-ticker.C:
				if sampling.Load() {
					sampler.sample()
				}
			case <-stopSampler:
				return
			}
		}
	}()

	for rep := 1; rep <= *repetitions; rep++ {
		sampler.reset()
		sampling.Store(true)

		times := make([]float64, 0, measured)
		for iter := 1; iter <= *iterations; iter++ {
			startIdx := (iter - 1) % len(nodes)

			node, height, elapsed, err := generateOTP(clients, nodes, startIdx, *offset, tooMany)
			if err != nil {
				fmt.Fprintf(os.Stderr, "rep %d iter %d: %v\n", rep, iter, err)
				os.Exit(1)
			}

			if iter <= *warmup {
				continue
			}

			times = append(times, elapsed)
			overall = append(overall, elapsed)

			row := []string{
				fmt.Sprintf("%d", iter),
				node,
				fmt.Sprintf("%d", height),
				fmt.Sprintf("%.3f", elapsed),
			}
			if err := w.Write(row); err != nil {
				fmt.Fprintf(os.Stderr, "failed to write row: %v\n", err)
				os.Exit(1)
			}
		}
		sampling.Store(false)

		m := medianMs(times)
		repMedians = append(repMedians, m)
		fmt.Printf("repetition %2d/%d: median %.3f ms (%.2f OTP/min) [iterations %d-%d]\n",
			rep, *repetitions, m, otpsPerMinute(m), *warmup+1, *iterations)

		if rep < *repetitions && *cooldown > 0 {
			fmt.Printf("cooldown %s...\n", *cooldown)
			time.Sleep(*cooldown)
		}
	}

	w.Flush()
	if err := w.Error(); err != nil {
		fmt.Fprintf(os.Stderr, "failed to flush CSV: %v\n", err)
		os.Exit(1)
	}

	close(stopSampler)
	<-samplerDone
	avgCPU, peakCPU, peakRSSMB := sampler.report()
	tooManyCount := tooMany.Load()

	om := medianMs(overall)
	fmt.Printf("overall median: %.3f ms (%.2f OTP/min) over %d samples\n", om, otpsPerMinute(om), len(overall))
	fmt.Printf("resources: cpu avg %.2f%% (peak %.2f%%), peak memory %.2f MB, too-many-requests errors: %d\n",
		avgCPU, peakCPU, peakRSSMB, tooManyCount)

	summaryPath := strings.TrimSuffix(*out, ".csv") + "_summary.csv"
	if err := writeSummaryCSV(summaryPath, repMedians, om); err != nil {
		fmt.Fprintf(os.Stderr, "failed to write summary: %v\n", err)
		os.Exit(1)
	}

	resourcesPath := strings.TrimSuffix(*out, ".csv") + "_resources.csv"
	if err := writeResourcesCSV(resourcesPath, avgCPU, peakCPU, peakRSSMB, tooManyCount); err != nil {
		fmt.Fprintf(os.Stderr, "failed to write resources: %v\n", err)
		os.Exit(1)
	}

	fmt.Printf("wrote %s\n", *out)
	fmt.Printf("wrote %s\n", summaryPath)
	fmt.Printf("wrote %s\n", resourcesPath)
}
