package main

import (
	"encoding/csv"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/rpc"
)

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

// processCPUSeconds returns the CPU time (user + system) consumed by the given
// process, in seconds, read from /proc/<pid>/stat.
func processCPUSeconds(pid int) (float64, error) {
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return 0, err
	}
	s := string(data)
	idx := strings.LastIndexByte(s, ')')
	if idx < 0 || idx+2 >= len(s) {
		return 0, fmt.Errorf("malformed /proc/<pid>/stat")
	}
	fields := strings.Fields(s[idx+2:])
	if len(fields) < 13 {
		return 0, fmt.Errorf("unexpected /proc/<pid>/stat field count %d", len(fields))
	}
	utime, err1 := strconv.ParseUint(fields[11], 10, 64)
	stime, err2 := strconv.ParseUint(fields[12], 10, 64)
	if err1 != nil || err2 != nil {
		return 0, fmt.Errorf("parsing /proc/<pid>/stat: %v %v", err1, err2)
	}
	const clockTicks = 100.0 // sysconf(_SC_CLK_TCK) on Linux
	return float64(utime+stime) / clockTicks, nil
}

// processRSSBytes returns the resident set size of the given process in bytes,
// read from /proc/<pid>/status.
func processRSSBytes(pid int) uint64 {
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", pid))
	if err != nil {
		return 0
	}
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
	return 0
}

// containerCPUSeconds returns the total CPU time consumed by the container's
// cgroup (cgroup v2 cpu.stat, microsecond resolution). This is accurate where
// the coarse /proc/<pid>/stat tick counter is not.
func containerCPUSeconds() (float64, error) {
	data, err := os.ReadFile("/sys/fs/cgroup/cpu.stat")
	if err != nil {
		return 0, err
	}
	for _, line := range strings.Split(string(data), "\n") {
		if strings.HasPrefix(line, "usage_usec ") {
			fields := strings.Fields(line)
			if len(fields) >= 2 {
				usec, err := strconv.ParseUint(fields[1], 10, 64)
				if err != nil {
					return 0, err
				}
				return float64(usec) / 1e6, nil
			}
		}
	}
	return 0, fmt.Errorf("usage_usec not found in cpu.stat")
}

// readCPUSeconds returns the best available CPU time source: the container
// cgroup when present, otherwise the given process's /proc tick counter.
func readCPUSeconds(pid int) (float64, error) {
	if c, err := containerCPUSeconds(); err == nil {
		return c, nil
	}
	return processCPUSeconds(pid)
}

type blocksResponse struct {
	Blocks []struct {
		Hash common.Hash `json:"hash"`
	} `json:"blocks"`
}

func (b blocksResponse) hashes() []common.Hash {
	out := make([]common.Hash, len(b.Blocks))
	for i, e := range b.Blocks {
		out[i] = e.Hash
	}
	return out
}

type cacheResult struct {
	Blocks    int     `json:"blocks"`
	ElapsedMs float64 `json:"elapsed_ms"`
}

// waitForBlocks polls the blocks endpoint until the server has cached at least
// min block hashes (or the timeout elapses).
func waitForBlocks(client *http.Client, blocksURL string, min int, timeout time.Duration) ([]common.Hash, error) {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		resp, err := client.Get(blocksURL)
		if err == nil {
			body, rerr := io.ReadAll(resp.Body)
			resp.Body.Close()
			if rerr == nil {
				var result blocksResponse
				if json.Unmarshal(body, &result) == nil && len(result.Blocks) >= min {
					return result.hashes(), nil
				}
			}
		}
		time.Sleep(200 * time.Millisecond)
	}
	return nil, fmt.Errorf("timed out after %s waiting for %d cached blocks", timeout, min)
}

// mineBlock advances the chain by one block. Best-effort: it is only meaningful
// against anvil and errors are ignored so the benchmark still runs (without new
// blocks) against other nodes.
func mineBlock(rpcURL string) error {
	client, err := rpc.Dial(rpcURL)
	if err != nil {
		return err
	}
	defer client.Close()

	var result json.RawMessage
	return client.Call(&result, "anvil_mine", "0x1")
}

// refreshCache asks the server to re-cache the latest block hashes and returns
// the server-side elapsed time.
func refreshCache(client *http.Client, url string) (cacheResult, error) {
	req, err := http.NewRequest(http.MethodPost, url, nil)
	if err != nil {
		return cacheResult{}, err
	}

	resp, err := client.Do(req)
	if err != nil {
		return cacheResult{}, err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return cacheResult{}, err
	}
	if resp.StatusCode != http.StatusOK {
		return cacheResult{}, fmt.Errorf("cache endpoint returned %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}

	var result cacheResult
	if err := json.Unmarshal(body, &result); err != nil {
		return cacheResult{}, err
	}
	return result, nil
}

// refreshesPerMinute converts the median cache-refresh latency (ms) into a
// sequential throughput expressed as full cache refreshes per minute.
func refreshesPerMinute(medianMs float64) float64 {
	if medianMs <= 0 {
		return 0
	}
	return 60000.0 / medianMs
}

// repStats holds the per-repetition aggregate reported in the summary CSV.
type repStats struct {
	median float64
	cpuPct float64
	memMB  float64
}

// writeSummaryCSV writes one row per repetition plus an overall row, mirroring
// the OTP and verify benchmark summaries.
func writeSummaryCSV(path string, stats []repStats, overallMedian float64) error {
	file, err := os.Create(path)
	if err != nil {
		return err
	}
	defer file.Close()

	w := csv.NewWriter(file)
	defer w.Flush()

	if err := w.Write([]string{"repetition", "median (ms)", "refreshes per minute", "cpu (%)", "server memory (MB)"}); err != nil {
		return err
	}
	for i, s := range stats {
		if err := w.Write([]string{
			fmt.Sprintf("%d", i+1),
			fmt.Sprintf("%.3f", s.median),
			fmt.Sprintf("%.2f", refreshesPerMinute(s.median)),
			fmt.Sprintf("%.2f", s.cpuPct),
			fmt.Sprintf("%.2f", s.memMB),
		}); err != nil {
			return err
		}
	}
	if err := w.Write([]string{
		"overall",
		fmt.Sprintf("%.3f", overallMedian),
		fmt.Sprintf("%.2f", refreshesPerMinute(overallMedian)),
		"",
		"",
	}); err != nil {
		return err
	}
	return w.Error()
}

// settleWarm polls the cache endpoint until refreshes stop paying the node's
// cold-start cost. A light node answers recently synced blocks from its
// in-memory block cache but must prove older ones (EIP-2935 + an execution-RPC
// eth_getProof) until it has observed enough heads, which costs seconds per
// refresh. Nothing the client can do speeds that up — the node caches blocks as
// wall-clock time passes and new heads arrive — so this waits it out before
// measuring, the way the other benchmarks' warmup discards cold samples.
// settleWarm waits until two consecutive refreshes are fast, i.e. the node is
// answering from its in-memory block cache instead of proving every older block.
// It is cheap and quiet when the node is already warm, so it can be called
// before each repetition to absorb mid-run cache resets.
func settleWarm(client *http.Client, url string) {
	deadline := time.Now().Add(warmTimeout)
	consecutive := 0
	waiting := false
	for time.Now().Before(deadline) {
		result, err := refreshCache(client, url)
		if err != nil {
			consecutive = 0
			time.Sleep(warmPollInterval)
			continue
		}
		if result.ElapsedMs <= warmThresholdMs {
			consecutive++
			if consecutive >= warmConsecutive {
				if waiting {
					fmt.Printf("node warmed up (%.3f ms)\n", result.ElapsedMs)
				}
				return
			}
		} else {
			consecutive = 0
			if waiting {
				fmt.Printf("  still cold: %.3f ms\n", result.ElapsedMs)
			} else {
				fmt.Printf("waiting for the node to settle (cold refresh %.3f ms)...\n", result.ElapsedMs)
				waiting = true
			}
		}
		time.Sleep(warmPollInterval)
	}
	fmt.Println("node still cold after warmup timeout, measuring anyway")
}

// A refresh can transiently fail if the light node restarts or the underlying
// consensus/execution endpoints blip. Retrying keeps one such blip from
// aborting a long run, mirroring how the OTP benchmark fails over between nodes.
const (
	refreshAttempts   = 5
	refreshRetryDelay = 3 * time.Second

	// settleWarm thresholds: the cold path costs seconds, the warm path a few
	// milliseconds, so anything under a quarter second is comfortably warm.
	warmThresholdMs  = 250
	warmConsecutive  = 2
	warmTimeout      = 3 * time.Minute
	warmPollInterval = 2 * time.Second
)

// refreshCacheRetry wraps refreshCache with retries. Retries only happen on
// error, so successful measurements are unaffected.
func refreshCacheRetry(client *http.Client, url, label string) (cacheResult, error) {
	var lastErr error
	for attempt := 1; attempt <= refreshAttempts; attempt++ {
		result, err := refreshCache(client, url)
		if err == nil {
			return result, nil
		}
		lastErr = err
		if attempt < refreshAttempts {
			fmt.Fprintf(os.Stderr, "%s: refresh failed (attempt %d/%d): %v; retrying in %s\n",
				label, attempt, refreshAttempts, err, refreshRetryDelay)
			time.Sleep(refreshRetryDelay)
		}
	}
	return cacheResult{}, lastErr
}

func main() {
	url := flag.String("url", "http://127.0.0.1:8080/cache", "cache refresh endpoint URL")
	blocksURL := flag.String("blocks-url", "http://127.0.0.1:8080/blocks", "blocks endpoint URL")
	rpcURL := flag.String("rpc-url", "http://127.0.0.1:8545", "node RPC URL used to mine a block before each repetition")
	mine := flag.Bool("mine", true, "mine a block before each measured refresh (anvil)")
	repetitions := flag.Int("repetitions", 10, "number of repetitions")
	iterations := flag.Int("iterations", 110, "total iterations per repetition (including warmup)")
	warmup := flag.Int("warmup", 10, "leading iterations per repetition discarded as warmup")
	serverPID := flag.Int("server-pid", 0, "PID of the server process to measure cpu/memory (0 = this process)")
	minBlocks := flag.Int("min-blocks", 7, "minimum cached blocks required before starting")
	waitTimeout := flag.Duration("wait-timeout", 60*time.Second, "how long to wait for the server to cache blocks")
	cooldown := flag.Duration("cooldown", 30*time.Second, "sleep between repetitions")
	out := flag.String("out", "cache_benchmark.csv", "output CSV path")
	flag.Parse()

	if *repetitions <= 0 || *iterations <= 0 || *warmup < 0 {
		fmt.Fprintln(os.Stderr, "repetitions and iterations must be > 0, warmup >= 0")
		os.Exit(1)
	}
	if *warmup >= *iterations {
		fmt.Fprintln(os.Stderr, "warmup must be less than iterations")
		os.Exit(1)
	}
	measured := *iterations - *warmup

	client := &http.Client{Timeout: 30 * time.Second}

	fmt.Printf("waiting for server to cache %d blocks...\n", *minBlocks)
	blocks, err := waitForBlocks(client, *blocksURL, *minBlocks, *waitTimeout)
	if err != nil {
		fmt.Fprintf(os.Stderr, "%v\n", err)
		os.Exit(1)
	}
	fmt.Printf("server cached %d blocks\n", len(blocks))

	pid := *serverPID
	if pid == 0 {
		pid = os.Getpid()
	}

	file, err := os.Create(*out)
	if err != nil {
		fmt.Fprintf(os.Stderr, "failed to create output: %v\n", err)
		os.Exit(1)
	}
	defer file.Close()

	// Raw per-iteration results. Per-repetition medians and resources go to the
	// summary CSV, mirroring the OTP and verify benchmarks.
	w := csv.NewWriter(file)
	defer w.Flush()
	if err := w.Write([]string{"iteration", "time taken (ms)"}); err != nil {
		fmt.Fprintf(os.Stderr, "failed to write header: %v\n", err)
		os.Exit(1)
	}

	var overall []float64
	stats := make([]repStats, 0, *repetitions)

	for rep := 1; rep <= *repetitions; rep++ {
		// The node is re-checked every repetition: it can drop back to the cold
		// path mid-run (e.g. it wipes its block cache after a missed head).
		settleWarm(client, *url)

		cpuBefore, cpuBeforeErr := readCPUSeconds(pid)
		wallStart := time.Now()

		times := make([]float64, 0, measured)

		for i := 1; i <= *iterations; i++ {
			if *mine {
				_ = mineBlock(*rpcURL)
			}

			result, err := refreshCacheRetry(client, *url, fmt.Sprintf("rep %d iter %d", rep, i))
			if err != nil {
				fmt.Fprintf(os.Stderr, "rep %d iter %d: %v\n", rep, i, err)
				os.Exit(1)
			}

			if i <= *warmup {
				continue
			}

			times = append(times, result.ElapsedMs)
			overall = append(overall, result.ElapsedMs)
			if err := w.Write([]string{strconv.Itoa(i), fmt.Sprintf("%.3f", result.ElapsedMs)}); err != nil {
				fmt.Fprintf(os.Stderr, "failed to write row: %v\n", err)
				os.Exit(1)
			}
		}

		memMB := float64(processRSSBytes(pid)) / (1024 * 1024)
		wall := time.Since(wallStart).Seconds()
		cpuPct := 0.0
		if cpuBeforeErr == nil {
			if cpuAfter, err := readCPUSeconds(pid); err == nil && wall > 0 {
				cpuPct = (cpuAfter - cpuBefore) / wall * 100
				if cpuPct < 0 {
					cpuPct = 0
				}
			}
		}

		m := medianMs(times)
		stats = append(stats, repStats{median: m, cpuPct: cpuPct, memMB: memMB})

		fmt.Printf("repetition %2d/%d: median %.3f ms (%.2f refreshes/min), cpu %.2f%%, server mem %.2f MB [iterations %d-%d]\n",
			rep, *repetitions, m, refreshesPerMinute(m), cpuPct, memMB, *warmup+1, *iterations)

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

	om := medianMs(overall)
	fmt.Printf("overall median: %.3f ms over %d samples\n", om, len(overall))

	summaryPath := strings.TrimSuffix(*out, ".csv") + "_summary.csv"
	if err := writeSummaryCSV(summaryPath, stats, om); err != nil {
		fmt.Fprintf(os.Stderr, "failed to write summary: %v\n", err)
		os.Exit(1)
	}

	fmt.Printf("wrote %s\n", *out)
	fmt.Printf("wrote %s\n", summaryPath)
}
