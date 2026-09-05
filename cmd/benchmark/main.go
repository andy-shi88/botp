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
	"sort"
	"time"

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

func measureGenerate(secret string) (string, time.Duration, error) {
	start := time.Now()

	blockHash, err := services.BlockHashFromLatest(3)
	if err != nil {
		return "", 0, err
	}
	hash := services.HashBlock(blockHash, secret)

	return hash, time.Since(start), nil
}

func measureVerify(client *http.Client, url, hash string) (time.Duration, bool, error) {
	body, err := json.Marshal(map[string]string{"hash": hash})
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
	fmt.Printf("verify response: %s\n", bodyBytes)

	return time.Since(start), resp.StatusCode == http.StatusOK, nil
}

type roundResult struct {
	medianGenerate time.Duration
	medianVerify   time.Duration
}

func main() {
	url := flag.String("url", "http://localhost:8080/verify", "verify endpoint url")
	secret := flag.String("secret", "supersecret", "secret value used when hashing")
	rounds := flag.Int("rounds", 10, "number of rounds to repeat")
	iterations := flag.Int("iterations", 10, "number of generate+verify samples per round")
	out := flag.String("out", "benchmark_results.csv", "output csv path")
	flag.Parse()

	if *rounds <= 0 || *iterations <= 0 {
		fmt.Fprintln(os.Stderr, "rounds and iterations must be positive")
		os.Exit(1)
	}

	client := &http.Client{Timeout: 30 * time.Second}

	results := make([]roundResult, 0, *rounds)
	for r := 1; r <= *rounds; r++ {
		genSamples := make([]time.Duration, 0, *iterations)
		verifySamples := make([]time.Duration, 0, *iterations)

		for i := 0; i < *iterations; i++ {
			hash, genDur, err := measureGenerate(*secret)
			if err != nil {
				fmt.Fprintf(os.Stderr, "round %d sample %d: generateHash failed: %v\n", r, i, err)
				os.Exit(1)
			}
			verifyDur, _, err := measureVerify(client, *url, hash)
			if err != nil {
				fmt.Fprintf(os.Stderr, "round %d sample %d: verify failed: %v\n", r, i, err)
				os.Exit(1)
			}
			genSamples = append(genSamples, genDur)
			verifySamples = append(verifySamples, verifyDur)
			time.Sleep(12 * time.Second)
		}

		res := roundResult{
			medianGenerate: median(genSamples),
			medianVerify:   median(verifySamples),
		}
		results = append(results, res)
		fmt.Printf("round %2d/%d: median generateHash %10s | median verify %10s\n",
			r, *rounds, res.medianGenerate.Round(time.Microsecond), res.medianVerify.Round(time.Microsecond))
	}

	file, err := os.Create(*out)
	if err != nil {
		fmt.Fprintf(os.Stderr, "failed to create csv: %v\n", err)
		os.Exit(1)
	}
	defer file.Close()

	writer := csv.NewWriter(file)
	defer writer.Flush()

	if err := writer.Write([]string{"round", "median_generate_ms", "median_verify_ms"}); err != nil {
		fmt.Fprintf(os.Stderr, "failed to write csv header: %v\n", err)
		os.Exit(1)
	}
	for i, res := range results {
		row := []string{
			fmt.Sprintf("%d", i+1),
			fmt.Sprintf("%.3f", float64(res.medianGenerate)/float64(time.Millisecond)),
			fmt.Sprintf("%.3f", float64(res.medianVerify)/float64(time.Millisecond)),
		}
		if err := writer.Write(row); err != nil {
			fmt.Fprintf(os.Stderr, "failed to write csv row: %v\n", err)
			os.Exit(1)
		}
	}
	if err := writer.Error(); err != nil {
		fmt.Fprintf(os.Stderr, "csv write error: %v\n", err)
		os.Exit(1)
	}

	fmt.Printf("results written to %s\n", *out)
}
