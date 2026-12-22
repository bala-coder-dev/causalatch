package replay

import (
	"encoding/json"
	"fmt"
	"testing"
)

func BenchmarkLargeInvestigation(b *testing.B) {
	for _, size := range []int{50000, 100000} {
		rows := make([]Span, size)
		for i := range rows {
			rows[i] = Span{Ref: Ref{"trace", fmt.Sprintf("%016x", i+1)}, StartNS: uint64(i + 1), EndNS: uint64(i + 2)}
			if i > 0 {
				rows[i].ParentID = rows[i-1].SpanID
			}
		}
		b.Run(fmt.Sprint(size), func(b *testing.B) {
			b.ReportAllocs()
			var bytes int
			for range b.N {
				body, err := json.Marshal(project("run", RuntimeEvidence{}, rows, false, "present"))
				if err != nil {
					b.Fatal(err)
				}
				bytes = len(body)
			}
			b.ReportMetric(float64(bytes), "response_bytes")
		})
	}
}
