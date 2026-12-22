package main

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"runtime/metrics"
	"strconv"
	"strings"
	"testing"
	"time"
)

type containerPeak struct {
	cpu     float64
	bytes   int64
	samples int
}

func collectLoadResources(t *testing.T) func() {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	heap := make(chan uint64, 1)
	go func() {
		ticker := time.NewTicker(100 * time.Millisecond)
		defer ticker.Stop()
		sample := []metrics.Sample{{Name: "/memory/classes/heap/objects:bytes"}}
		var peak uint64
		for {
			metrics.Read(sample)
			peak = max(peak, sample[0].Value.Uint64())
			select {
			case <-ctx.Done():
				heap <- peak
				return
			case <-ticker.C:
			}
		}
	}()
	docker := make(chan map[string]containerPeak, 1)
	enabled := os.Getenv("CAUSALATCH_PERF_STATS") == "1"
	go func() {
		peaks := map[string]containerPeak{}
		defer func() { docker <- peaks }()
		if !enabled {
			return
		}
		names := []string{"causalatch-perf-clickhouse-1", "causalatch-perf-normalizer-1", "causalatch-perf-collector-1"}
		for ctx.Err() == nil {
			sample, stop := context.WithTimeout(ctx, 5*time.Second)
			args := append([]string{"stats", "--no-stream", "--format", "{{json .}}"}, names...)
			output, err := exec.CommandContext(sample, "docker", args...).Output()
			stop()
			if err == nil {
				for _, line := range strings.Split(string(output), "\n") {
					var row struct{ Name, CPUPerc, MemUsage string }
					if json.Unmarshal([]byte(line), &row) != nil {
						continue
					}
					cpu, err := strconv.ParseFloat(strings.TrimSuffix(row.CPUPerc, "%"), 64)
					memory, _, _ := strings.Cut(row.MemUsage, "/")
					size := dockerMemory(strings.TrimSpace(memory))
					if err != nil || size <= 0 {
						continue
					}
					p := peaks[row.Name]
					p.cpu = max(p.cpu, cpu)
					p.bytes = max(p.bytes, size)
					p.samples++
					peaks[row.Name] = p
				}
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(time.Second):
			}
		}
	}()
	return func() {
		cancel()
		t.Logf("load_test_sampled_peak_go_heap_bytes=%d", <-heap)
		peaks := <-docker
		for _, name := range []string{"causalatch-perf-clickhouse-1", "causalatch-perf-normalizer-1", "causalatch-perf-collector-1"} {
			if p, ok := peaks[name]; ok {
				t.Logf("container=%s samples=%d sampled_peak_cpu_pct=%.2f sampled_peak_memory_bytes=%d", name, p.samples, p.cpu, p.bytes)
			}
		}
		if enabled && len(peaks) != 3 {
			t.Error("Docker resource samples missing; check Docker CLI and isolated project")
		}
	}
}

func dockerMemory(raw string) int64 {
	for _, unit := range []struct {
		suffix     string
		multiplier float64
	}{{"GiB", 1 << 30}, {"MiB", 1 << 20}, {"KiB", 1 << 10}, {"B", 1}} {
		if n, ok := strings.CutSuffix(raw, unit.suffix); ok {
			size, err := strconv.ParseFloat(strings.TrimSpace(n), 64)
			if err == nil {
				return int64(size * unit.multiplier)
			}
		}
	}
	return 0
}
