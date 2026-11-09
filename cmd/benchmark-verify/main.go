package main

import (
	"bytes"
	"encoding/csv"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"runtime"
	"runtime/debug"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/ethereum/go-ethereum/common"

	"andy-shi88/botp/services"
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

func otpsPerMinute(medianMs float64) float64 {
	if medianMs <= 0 {
		return 0
	}
	return 60000.0 / medianMs
}

func dms(d time.Duration) float64 {
	return float64(d) / float64(time.Millisecond)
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
	// After the " (comm)" field, field 14 (utime) and field 15 (stime) land at
	// indices 11 and 12 of the remaining fields.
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

type repStats struct {
	median float64
	cpuPct float64
	peakMB float64
}

func fetchBlocks(client *http.Client, blocksURL string) ([]common.Hash, error) {
	resp, err := client.Get(blocksURL)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	var result blocksResponse
	if err := json.Unmarshal(body, &result); err != nil {
		return nil, err
	}
	return result.hashes(), nil
}

// waitForBlocks polls the blocks endpoint until the server has cached at least
// min block hashes (or the timeout elapses).
func waitForBlocks(client *http.Client, blocksURL string, min int, timeout time.Duration) ([]common.Hash, error) {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		blocks, err := fetchBlocks(client, blocksURL)
		if err == nil && len(blocks) >= min {
			return blocks, nil
		}
		time.Sleep(200 * time.Millisecond)
	}
	return nil, fmt.Errorf("timed out after %s waiting for %d cached blocks", timeout, min)
}

// verify POSTs an OTP to the verify endpoint and returns the latency, whether
// the server accepted it, and any error.
func verify(client *http.Client, url, otp string) (time.Duration, bool, error) {
	body, err := json.Marshal(map[string]string{"otp": otp})
	if err != nil {
		return 0, false, err
	}
	req, err := http.NewRequest(http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return 0, false, err
	}
	req.Header.Set("Content-Type", "application/json")

	start := time.Now()
	resp, err := client.Do(req)
	if err != nil {
		return 0, false, err
	}
	defer resp.Body.Close()

	bodyBytes, err := io.ReadAll(resp.Body)
	if err != nil {
		return 0, false, err
	}
	var result struct {
		Valid bool `json:"valid"`
	}
	if err := json.Unmarshal(bodyBytes, &result); err != nil {
		return time.Since(start), false, err
	}
	return time.Since(start), result.Valid, nil
}

func main() {
	url := flag.String("url", "http://127.0.0.1:8080/verify", "verify endpoint URL")
	blocksURL := flag.String("blocks-url", "http://127.0.0.1:8080/blocks", "blocks endpoint URL")
	secret := flag.String("secret", "supersecret", "secret used to generate OTPs (must match the server's)")
	iterations := flag.Int("iterations", 110, "total iterations per repetition (including warmup)")
	warmup := flag.Int("warmup", 10, "leading iterations per repetition discarded as warmup")
	repetitions := flag.Int("repetitions", 10, "number of repetitions")
	serverPID := flag.Int("server-pid", 0, "PID of the server process to measure cpu/memory (0 = this process)")
	minBlocks := flag.Int("min-blocks", 7, "minimum cached blocks required before starting")
	waitTimeout := flag.Duration("wait-timeout", 60*time.Second, "how long to wait for the server to cache blocks")
	cooldown := flag.Duration("cooldown", 30*time.Second, "sleep between repetitions")
	out := flag.String("out", "verify_benchmark.csv", "output CSV path")
	flag.Parse()

	if *iterations <= 0 || *repetitions <= 0 || *warmup < 0 {
		fmt.Fprintln(os.Stderr, "iterations and repetitions must be > 0, warmup >= 0")
		os.Exit(1)
	}
	if *warmup >= *iterations {
		fmt.Fprintln(os.Stderr, "warmup must be less than iterations")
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

	// Pre-generate the OTPs against the server's cached block hashes. Generation
	// time is not part of the measurement.
	otps := make([]string, *iterations)
	for i := 0; i < *iterations; i++ {
		otps[i] = services.HashToTOTP(blocks[i%len(blocks)], *secret)
	}

	file, err := os.Create(*out)
	if err != nil {
		fmt.Fprintf(os.Stderr, "failed to create output: %v\n", err)
		os.Exit(1)
	}
	defer file.Close()

	w := csv.NewWriter(file)
	defer w.Flush()
	if err := w.Write([]string{"iteration", "time taken (ms)"}); err != nil {
		fmt.Fprintf(os.Stderr, "failed to write header: %v\n", err)
		os.Exit(1)
	}

	measured := *iterations - *warmup
	var overall []float64

	repStatsList := make([]repStats, 0, *repetitions)

	for rep := 1; rep <= *repetitions; rep++ {
		// Run GC between repetitions.
		runtime.GC()
		debug.FreeOSMemory()

		cpuBefore, cpuBeforeErr := readCPUSeconds(pid)
		wallStart := time.Now()
		peakRSS := uint64(0)

		times := make([]float64, 0, measured)
		invalid := 0

		for i := 1; i <= *iterations; i++ {
			d, valid, err := verify(client, *url, otps[i-1])
			if err != nil {
				fmt.Fprintf(os.Stderr, "rep %d iter %d: %v\n", rep, i, err)
				os.Exit(1)
			}
			if !valid {
				invalid++
			}

			if i <= *warmup {
				continue
			}

			times = append(times, dms(d))
			overall = append(overall, dms(d))
			if err := w.Write([]string{strconv.Itoa(i), fmt.Sprintf("%.3f", dms(d))}); err != nil {
				fmt.Fprintf(os.Stderr, "failed to write row: %v\n", err)
				os.Exit(1)
			}
		}

		// Sample the server's resident set size once per repetition (memory is
		// stable over the ~10ms window, so an end-of-rep reading is representative).
		peakRSS = processRSSBytes(pid)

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
		peakMB := float64(peakRSS) / (1024 * 1024)
		repStatsList = append(repStatsList, repStats{m, cpuPct, peakMB})

		fmt.Printf("repetition %2d/%d: median %.3f ms (%.2f OTP/min), cpu %.2f%%, server mem %.2f MB (invalid=%d)\n",
			rep, *repetitions, m, otpsPerMinute(m), cpuPct, peakMB, invalid)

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
	fmt.Printf("overall median: %.3f ms (%.2f OTP/min) over %d samples\n", om, otpsPerMinute(om), len(overall))

	summaryPath := strings.TrimSuffix(*out, ".csv") + "_summary.csv"
	if err := writeSummaryCSV(summaryPath, repStatsList, om); err != nil {
		fmt.Fprintf(os.Stderr, "failed to write summary: %v\n", err)
		os.Exit(1)
	}

	fmt.Printf("wrote %s\n", *out)
	fmt.Printf("wrote %s\n", summaryPath)
}

func writeSummaryCSV(path string, stats []repStats, overallMedian float64) error {
	file, err := os.Create(path)
	if err != nil {
		return err
	}
	defer file.Close()

	w := csv.NewWriter(file)
	defer w.Flush()

	if err := w.Write([]string{"repetition", "median (ms)", "otp per minute", "cpu (%)", "server memory (MB)"}); err != nil {
		return err
	}
	for i, s := range stats {
		if err := w.Write([]string{
			fmt.Sprintf("%d", i+1),
			fmt.Sprintf("%.3f", s.median),
			fmt.Sprintf("%.2f", otpsPerMinute(s.median)),
			fmt.Sprintf("%.2f", s.cpuPct),
			fmt.Sprintf("%.2f", s.peakMB),
		}); err != nil {
			return err
		}
	}
	if err := w.Write([]string{
		"overall",
		fmt.Sprintf("%.3f", overallMedian),
		fmt.Sprintf("%.2f", otpsPerMinute(overallMedian)),
		"",
		"",
	}); err != nil {
		return err
	}
	return w.Error()
}
