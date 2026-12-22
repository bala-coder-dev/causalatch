package replay

import (
	"encoding/json"
	"fmt"
	"testing"
)

func BenchmarkInvestigation(b *testing.B) {
	for _, size := range []int{1000, 10000} {
		spans := make([]Span, size)
		for i := range spans {
			spans[i] = Span{Ref: Ref{"trace", fmt.Sprintf("%016x", i+1)}, StartNS: uint64(i + 1), EndNS: uint64(i + 2)}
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
		b.Run(fmt.Sprintf("api_projection/%d", size), func(b *testing.B) {
			b.ReportAllocs()
			bytes := 0
			for range b.N {
				output, err := json.Marshal(project("run", RuntimeEvidence{}, spans, false, "present"))
				if err != nil {
					b.Fatal(err)
				}
				bytes = len(output)
			}
			b.ReportMetric(float64(bytes), "response_bytes")
		})
	}
}
