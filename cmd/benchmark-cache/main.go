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
	Blocks []common.Hash `json:"blocks"`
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
					return result.Blocks, nil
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

func main() {
	url := flag.String("url", "http://127.0.0.1:8080/cache", "cache refresh endpoint URL")
	blocksURL := flag.String("blocks-url", "http://127.0.0.1:8080/blocks", "blocks endpoint URL")
	rpcURL := flag.String("rpc-url", "http://127.0.0.1:8545", "node RPC URL used to mine a block before each repetition")
	mine := flag.Bool("mine", true, "mine a block before each measured refresh (anvil)")
	repetitions := flag.Int("repetitions", 10, "number of repetitions")
	warmup := flag.Int("warmup", 3, "leading refreshes discarded as warmup")
	serverPID := flag.Int("server-pid", 0, "PID of the server process to measure cpu/memory (0 = this process)")
	minBlocks := flag.Int("min-blocks", 7, "minimum cached blocks required before starting")
	waitTimeout := flag.Duration("wait-timeout", 60*time.Second, "how long to wait for the server to cache blocks")
	cooldown := flag.Duration("cooldown", 5*time.Second, "sleep between repetitions")
	out := flag.String("out", "cache_benchmark.csv", "output CSV path")
	flag.Parse()

	if *repetitions <= 0 || *warmup < 0 {
		fmt.Fprintln(os.Stderr, "repetitions must be > 0, warmup >= 0")
		os.Exit(1)
	}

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

	// Warm up the RPC connection and the server's cache path before measuring.
	for i := 0; i < *warmup; i++ {
		if *mine {
			_ = mineBlock(*rpcURL)
		}
		if _, err := refreshCache(client, *url); err != nil {
			fmt.Fprintf(os.Stderr, "warmup %d: %v\n", i+1, err)
			os.Exit(1)
		}
	}

	file, err := os.Create(*out)
	if err != nil {
		fmt.Fprintf(os.Stderr, "failed to create output: %v\n", err)
		os.Exit(1)
	}
	defer file.Close()

	w := csv.NewWriter(file)
	defer w.Flush()
	if err := w.Write([]string{"repetition", "time taken (ms)", "cpu usage (%)", "memory usage (MB)"}); err != nil {
		fmt.Fprintf(os.Stderr, "failed to write header: %v\n", err)
		os.Exit(1)
	}

	times := make([]float64, 0, *repetitions)

	for rep := 1; rep <= *repetitions; rep++ {
		if *mine {
			_ = mineBlock(*rpcURL)
		}

		cpuBefore, cpuBeforeErr := readCPUSeconds(pid)
		wallStart := time.Now()

		result, err := refreshCache(client, *url)
		if err != nil {
			fmt.Fprintf(os.Stderr, "rep %d: %v\n", rep, err)
			os.Exit(1)
		}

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
		memMB := float64(processRSSBytes(pid)) / (1024 * 1024)

		times = append(times, result.ElapsedMs)
		if err := w.Write([]string{
			strconv.Itoa(rep),
			fmt.Sprintf("%.3f", result.ElapsedMs),
			fmt.Sprintf("%.2f", cpuPct),
			fmt.Sprintf("%.2f", memMB),
		}); err != nil {
			fmt.Fprintf(os.Stderr, "failed to write row: %v\n", err)
			os.Exit(1)
		}

		fmt.Printf("repetition %2d/%d: cached %d blocks in %.3f ms, cpu %.2f%%, mem %.2f MB\n",
			rep, *repetitions, result.Blocks, result.ElapsedMs, cpuPct, memMB)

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

	fmt.Printf("overall median: %.3f ms over %d repetitions\n", medianMs(times), len(times))
	fmt.Printf("wrote %s\n", *out)
}
