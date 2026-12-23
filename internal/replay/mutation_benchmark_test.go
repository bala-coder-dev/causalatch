package replay

import "testing"

func BenchmarkVerifiedMutationProjection(b *testing.B) {
	version := 2
	rows := []Record{
		{ID: "seed", Kind: "state.seeded", Version: 1},
		{ID: "request", Kind: "mutation.requested"},
		{ID: "policy", Kind: "policy.evaluated", Parent: "request", Decision: "allowed", DeadlineMS: 10, ElapsedMS: 5},
		{ID: "dispatch", Kind: "operation.dispatched", Parent: "policy"},
		{ID: "execution", Kind: "operation.executed", Parent: "dispatch"},
		{ID: "commit", Kind: "mutation.committed", Parent: "execution", Version: 2},
		{ID: "verified", Kind: "mutation.verified", Parent: "commit", Version: 2},
		{ID: "terminal", Kind: "incident.completed"},
	}
	for i := range rows {
		rows[i].Resource, rows[i].Operation = "ticket", "assign"
		rows[i].Sequence, rows[i].AtMS = i+1, int64(i+1)
	}
	fixture := RuntimeEvidence{Records: rows, TicketVersion: &version}
	b.ReportAllocs()
	for b.Loop() {
		view := project(sampleRun, fixture, nil, true, "disabled")
		if len(view.Explanation.Mutations) != 1 || !view.Explanation.Mutations[0].Verified {
			b.Fatal("verified mutation fixture failed proof")
		}
	}
}
