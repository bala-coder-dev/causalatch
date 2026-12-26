package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"causalatch/internal/replay"
	bolt "go.etcd.io/bbolt"
)

// This fixture is copied unchanged into the baseline and candidate archives.
func BenchmarkCode1(b *testing.B) {
	for _, size := range []int{10, replay.MaxEvidence} {
		b.Run(fmt.Sprint(size), func(b *testing.B) {
			path := filepath.Join(b.TempDir(), "runtime.db")
			const run = "def1234567890abc1234567890abcdef"
			db, err := openStore(path)
			if err != nil {
				b.Fatal(err)
			}
			if err := db.Update(func(tx *bolt.Tx) error {
				for i := range size {
					if err := putRecord(tx, Record{ID: fmt.Sprintf("event-%05d", i), Run: run, Kind: "operation.started", At: int64(i + 1)}); err != nil {
						return err
					}
				}
				return nil
			}); err != nil {
				b.Fatal(err)
			}
			if err := db.Close(); err != nil {
				b.Fatal(err)
			}
			reader := incidentReader{path}
			handler := replay.Engine{Runtime: reader}.Handler()
			endpoint := "/api/v1/incidents/" + run
			call := func(url, tag string) *httptest.ResponseRecorder {
				request := httptest.NewRequest(http.MethodGet, url, nil)
				if tag != "" {
					request.Header.Set("If-None-Match", tag)
				}
				response := httptest.NewRecorder()
				handler.ServeHTTP(response, request)
				return response
			}
			warm := call(endpoint, "")
			tag := warm.Header().Get("ETag")
			if warm.Code != http.StatusOK || tag == "" {
				b.Fatalf("fixture returned %d", warm.Code)
			}
			for _, operation := range []struct {
				name, url, tag string
				status         int
			}{
				{"list", "/api/v1/incidents", "", http.StatusOK},
				{"detail", endpoint, "", http.StatusOK},
				{"conditional", endpoint, tag, http.StatusNotModified},
			} {
				b.Run(operation.name, func(b *testing.B) {
					b.ReportAllocs()
					times := make([]time.Duration, 0, b.N)
					b.ResetTimer()
					for range b.N {
						start := time.Now()
						response := call(operation.url, operation.tag)
						times = append(times, time.Since(start))
						if response.Code != operation.status {
							b.Fatalf("%s returned %d", operation.name, response.Code)
						}
					}
					b.StopTimer()
					slices.Sort(times)
					for _, p := range []int{50, 95, 99} {
						b.ReportMetric(float64(times[(len(times)*p-1)/100]), fmt.Sprintf("p%d-ns", p))
					}
				})
			}
			b.Run("checkpoint-validation", func(b *testing.B) {
				db, err := openCheckpointDB(path)
				if err != nil {
					b.Fatal(err)
				}
				defer db.Close()
				b.ReportAllocs()
				b.ResetTimer()
				for range b.N {
					if err := db.View(func(tx *bolt.Tx) error {
						if err := validateCheckpointRuntime(tx); err != nil {
							return err
						}
						return writeCheckpointBolt(tx, "", "")
					}); err != nil {
						b.Fatal(err)
					}
				}
			})
		})
	}
}
