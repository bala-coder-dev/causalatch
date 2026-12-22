package replay

import (
	"reflect"
	"slices"
	"testing"
)

func TestMutationOutcomes(t *testing.T) {
	for _, tc := range []struct {
		name, want string
		records    int
		edit       func([]Record)
		terminal   string
		verified   bool
	}{
		{"commit and verify", "COMMITTED", 6, nil, "incident.completed", true},
		{"commit without verification", "COMMITTED", 5, nil, "incident.completed", false},
		{"denied", "REJECTED_BEFORE_DISPATCH", 2, func(r []Record) { r[1].Decision = "denied" }, "incident.denied", false},
		{"failed tool", "EXECUTION_FAILED", 4, func(r []Record) { r[3].Failed = true }, "incident.failed", false},
		{"rolled back", "ROLLED_BACK", 5, func(r []Record) { r[4].Kind = "mutation.rolled_back"; r[4].Failed = true; r[4].Version = 0 }, "incident.failed", false},
		{"executed without commit", "EXECUTED_NOT_COMMITTED", 4, nil, "incident.failed", false},
		{"open execution", "UNKNOWN", 4, nil, "", false},
		{"missing link in commit chain", "UNKNOWN", 6, func(r []Record) { r[3].Parent = "missing" }, "incident.completed", false},
		{"mismatched verification", "COMMITTED", 6, func(r []Record) { r[5].Version = 3 }, "incident.completed", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			records := []Record{
				{ID: "request", Kind: "mutation.requested"},
				{ID: "policy", Kind: "policy.evaluated", Parent: "request", Decision: "allowed"},
				{ID: "dispatch", Kind: "operation.dispatched", Parent: "policy"},
				{ID: "execution", Kind: "operation.executed", Parent: "dispatch"},
				{ID: "commit", Kind: "mutation.committed", Parent: "execution", Version: 2},
				{ID: "verify", Kind: "mutation.verified", Parent: "commit", Version: 2},
			}[:tc.records]
			if tc.edit != nil {
				tc.edit(records)
			}
			for i := range records {
				records[i].Operation = "assign"
				records[i].Resource = "ticket"
				records[i].Sequence = i + 2
				records[i].AtMS = int64(i + 2)
			}
			records = append(records, Record{ID: "seed", Kind: "state.seeded", Version: 1, Sequence: 1, AtMS: 1})
			if tc.terminal != "" {
				records = append(records, Record{ID: "terminal", Kind: tc.terminal, Sequence: 9, AtMS: 9})
			}
			version := 1
			if tc.want == "COMMITTED" {
				version = 2
			}
			evidence := RuntimeEvidence{Records: records, TicketVersion: &version}
			result := project("run", evidence, nil, true, "missing")
			got := result.Explanation.Mutations[0]
			if got.Outcome != tc.want || got.Verified != tc.verified {
				t.Fatalf("got %+v", got)
			}
			slices.Reverse(records)
			if !reflect.DeepEqual(result, project("run", evidence, nil, true, "missing")) {
				t.Fatal("replay changed when records were reordered")
			}
		})
	}
}

func TestTelemetryCannotProveMutation(t *testing.T) {
	view := project("run", RuntimeEvidence{}, []Span{{Ref: Ref{"trace", "s"}, Operation: "execute_tool", RecordID: "write-commit", StartNS: 4, EndNS: 9}}, false, "present")
	if view.Explanation.Outcome != "UNKNOWN" || view.TicketVersion != nil || view.Explanation.Complete || len(view.Explanation.Mutations) != 0 ||
		!slices.Contains(view.Graph.Issues, Issue{"missing_correlation", "span:trace:s", "record:write-commit"}) {
		t.Fatal("telemetry was promoted into authoritative evidence")
	}
}
