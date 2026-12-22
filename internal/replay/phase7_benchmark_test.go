package replay

import (
	"encoding/json"
	"fmt"
	"testing"
)

func BenchmarkPhase7Projection(b *testing.B) {
	for _, size := range []int{10000, 20000, 50000, 100000} {
		spans := make([]Span, size)
		for i := range spans {
			spans[i] = Span{Ref: Ref{sampleRun, fmt.Sprintf("%016x", i+1)}, StartNS: uint64(i + 1), EndNS: uint64(i + 2)}
			if i > 0 {
				spans[i].ParentID = spans[i-1].SpanID
				if i%8 == 0 {
					spans[i].Links = []Ref{spans[0].Ref}
				}
			}
		}
		b.Run(fmt.Sprintf("graph/%d", size), func(b *testing.B) {
			b.ReportAllocs()
			for range b.N {
				combine(RuntimeEvidence{}, spans)
			}
		})
		b.Run(fmt.Sprintf("json/%d", size), func(b *testing.B) {
			b.ReportAllocs()
			var length int
			for range b.N {
				body, err := json.Marshal(project(sampleRun, RuntimeEvidence{}, spans, false, "present"))
				if err != nil {
					b.Fatal(err)
				}
				length = len(body)
			}
			b.ReportMetric(float64(length), "response_bytes")
		})
	}
}
