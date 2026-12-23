package main

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"testing"
	"time"
)

func qualificationMode() bool {
	return os.Getenv("CAUSALATCH_QUALIFICATION") == "1"
}

func qualificationTrace(workload string) []byte {
	digest := sha256.Sum256([]byte("causalatch-qualification-v1/" + workload))
	return digest[:16]
}

func qualificationRequests(t *testing.T, name string, samples []time.Duration, elapsed time.Duration, counts [600]int) {
	t.Helper()
	statuses := map[int]int{}
	for code, n := range counts {
		if n > 0 {
			statuses[code] = n
		}
	}
	encoded, _ := json.Marshal(statuses)
	if len(samples) == 0 || elapsed <= 0 {
		t.Logf("qualification_workload=%s samples=%d statuses=%s", name, len(samples), encoded)
		return
	}
	t.Logf("qualification_workload=%s samples=%d p50_ms=%.2f p95_ms=%.2f p99_ms=%.2f req_per_s=%.2f statuses=%s",
		name, len(samples), milliseconds(percentile(samples, 50)), milliseconds(percentile(samples, 95)),
		milliseconds(percentile(samples, 99)), float64(len(samples))/elapsed.Seconds(), encoded)
}

func qualificationPollFailure(res *http.Response, expected string) error {
	// Read only on failure, with a cap above the qualified 20K-span body.
	const limit = 16 << 20
	var result struct {
		Explanation struct {
			TelemetryEvidence string `json:"telemetryEvidence"`
			Complete          bool   `json:"complete"`
		} `json:"explanation"`
	}
	data, err := io.ReadAll(io.LimitReader(res.Body, limit))
	if err == nil {
		err = json.Unmarshal(data, &result)
	}
	return fmt.Errorf("unexpected poll response %d, ETag present=%t match=%t, telemetry=%q complete=%t sampled_body_bytes=%d decode_error=%v",
		res.StatusCode, res.Header.Get("ETag") != "", res.Header.Get("ETag") == expected,
		result.Explanation.TelemetryEvidence, result.Explanation.Complete, len(data), err)
}
