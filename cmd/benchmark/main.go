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
	"path/filepath"
	"runtime/debug"
	"sort"
	"time"

	"github.com/ethereum/go-ethereum/common"

	"andy-shi88/botp/services"
)

func median(durations []time.Duration) time.Duration {
	if len(durations) == 0 {
		return 0
	}
	sorted := make([]time.Duration, len(durations))
	copy(sorted, durations)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i] < sorted[j] })

	if len(sorted)%2 == 1 {
		return sorted[len(sorted)/2]
	}
	return (sorted[len(sorted)/2-1] + sorted[len(sorted)/2]) / 2
}

func ms(d time.Duration) string {
	return fmt.Sprintf("%.3f", float64(d)/float64(time.Millisecond))
}

func flatten(runs [][]time.Duration) []time.Duration {
	total := 0
	for _, samples := range runs {
		total += len(samples)
	}
	all := make([]time.Duration, 0, total)
	for _, samples := range runs {
		all = append(all, samples...)
	}
	return all
}

func measureFetch() (time.Duration, error) {
	start := time.Now()
	if _, err := services.BlockHashFromLatest(3); err != nil {
		return 0, err
	}
	return time.Since(start), nil
}

func measureHash(blockHash common.Hash, secret string) time.Duration {
	start := time.Now()
	_ = services.HashBlock(blockHash, secret)
	return time.Since(start)
}

func measureGenerate(secret string) (string, time.Duration, error) {
	start := time.Now()

	blockHash, err := services.BlockHashFromLatest(3)
	if err != nil {
		return "", 0, err
	}
	otp := services.HashToTOTP(blockHash, secret)

	return otp, time.Since(start), nil
}

func measureVerify(client *http.Client, url, hash string) (time.Duration, bool, error) {
	body, err := json.Marshal(map[string]string{"otp": hash})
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

func runBenchmark(
	name string,
	passes, warmup, measured int,
	cooldown time.Duration,
	setup func(pass int) error,
	fn func(i int) (time.Duration, error),
) ([][]time.Duration, error) {
	runs := make([][]time.Duration, 0, passes)
	for p := 1; p <= passes; p++ {
		if p > 1 && cooldown > 0 {
			time.Sleep(cooldown)
		}

		if setup != nil {
			if err := setup(p); err != nil {
				return nil, fmt.Errorf("pass %d setup: %w", p, err)
			}
		}

		for i := 0; i < warmup; i++ {
			if _, err := fn(i); err != nil {
				return nil, fmt.Errorf("pass %d warmup %d: %w", p, i+1, err)
			}
		}

		samples := make([]time.Duration, 0, measured)
		for i := 0; i < measured; i++ {
			d, err := fn(i)
			if err != nil {
				return nil, fmt.Errorf("pass %d iteration %d: %w", p, i+1, err)
			}
			samples = append(samples, d)
		}

		runs = append(runs, samples)
		fmt.Printf("%-8s pass %2d/%d: median %10s\n", name, p, passes, median(samples).Round(time.Microsecond))
		debug.FreeOSMemory()
	}
	return runs, nil
}

func writeCSV(path string, runs [][]time.Duration) error {
	file, err := os.Create(path)
	if err != nil {
		return err
	}
	defer file.Close()

	writer := csv.NewWriter(file)
	defer writer.Flush()

	if err := writer.Write([]string{"pass", "median_ms"}); err != nil {
		return err
	}
	for p, samples := range runs {
		if err := writer.Write([]string{fmt.Sprintf("%d", p+1), ms(median(samples))}); err != nil {
			return err
		}
	}
	return writer.Error()
}

func main() {
	url := flag.String("url", "http://localhost:8080/verify", "verify endpoint url")
	secret := flag.String("secret", "supersecret", "secret value used when hashing")
	warmup := flag.Int("warmup", 10, "warmup iterations per pass (discarded)")
	measured := flag.Int("measured", 100, "measured iterations per pass")
	passes := flag.Int("passes", 10, "number of passes")
	cooldown := flag.Duration("cooldown", 5*time.Second, "sleep between passes to cool down")
	outdir := flag.String("outdir", ".", "directory to write fetching.csv, generate.csv, verify.csv")
	gc := flag.Bool("gc", false, "enable garbage collection during benchmark")
	flag.Parse()

	if !*gc {
		debug.SetGCPercent(-1)
		defer debug.SetGCPercent(100)
		fmt.Println("GC disabled during benchmark")
	}

	if *warmup < 0 || *measured <= 0 || *passes <= 0 {
		fmt.Fprintln(os.Stderr, "warmup must be >= 0, measured and passes must be > 0")
		os.Exit(1)
	}

	if err := os.MkdirAll(*outdir, 0o755); err != nil {
		fmt.Fprintf(os.Stderr, "failed to create output directory: %v\n", err)
		os.Exit(1)
	}

	client := &http.Client{Timeout: 30 * time.Second}

	// fetchRuns, err := runBenchmark("fetching", *passes, *warmup, *measured, *cooldown, nil,
	// 	func(i int) (time.Duration, error) {
	// 		return measureFetch()
	// 	})
	// if err != nil {
	// 	fmt.Fprintln(os.Stderr, "fetching benchmark failed:", err)
	// 	os.Exit(1)
	// }

	var generateBlock common.Hash
	generateRuns, err := runBenchmark("generate", *passes, *warmup, *measured, *cooldown,
		func(pass int) error {
			blockHash, err := services.BlockHashFromLatest(3)
			if err != nil {
				return err
			}
			generateBlock = blockHash
			return nil
		},
		func(i int) (time.Duration, error) {
			return measureHash(generateBlock, *secret), nil
		})
	if err != nil {
		fmt.Fprintln(os.Stderr, "generate benchmark failed:", err)
		os.Exit(1)
	}

	var verifyHash string
	verifyRuns, err := runBenchmark("verify", *passes, *warmup, *measured, *cooldown,
		func(pass int) error {
			hash, _, err := measureGenerate(*secret)
			if err != nil {
				return err
			}
			verifyHash = hash
			return nil
		},
		func(i int) (time.Duration, error) {
			d, valid, err := measureVerify(client, *url, verifyHash)
			if err != nil {
				return 0, err
			}
			if !valid {
				fmt.Fprintln(os.Stderr, "warning: verify returned valid=false")
			}
			return d, nil
		})
	if err != nil {
		fmt.Fprintln(os.Stderr, "verify benchmark failed:", err)
		os.Exit(1)
	}

	outputs := []struct {
		name string
		runs [][]time.Duration
	}{
		// {"fetching.csv", fetchRuns},
		{"generate.csv", generateRuns},
		{"verify.csv", verifyRuns},
	}

	for _, o := range outputs {
		path := filepath.Join(*outdir, o.name)
		if err := writeCSV(path, o.runs); err != nil {
			fmt.Fprintf(os.Stderr, "failed to write %s: %v\n", path, err)
			os.Exit(1)
		}
		fmt.Printf("wrote %s (overall median %s)\n", path, median(flatten(o.runs)).Round(time.Microsecond))
	}
}
