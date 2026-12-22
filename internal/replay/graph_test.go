package replay

import (
	"reflect"
	"slices"
	"testing"
)

func TestGraphRelationships(t *testing.T) {
	records := []Record{
		{ID: "root", AtMS: 1, Sequence: 1},
		{ID: "left", Parent: "root", AtMS: 2, Sequence: 2, WaitFor: []string{"shared", "shared"}},
		{ID: "right", Parent: "root", AtMS: 3, Sequence: 3, WaitFor: []string{"shared"}},
		{ID: "shared", Parent: "root", AtMS: 4, Sequence: 4, WaitFor: []string{"left"}},
		{ID: "join", Parent: "root", AtMS: 5, Sequence: 5, WaitFor: []string{"left", "right", "missing"}},
	}
	parent := Span{Ref: Ref{"trace", "parent"}, RecordID: "root", StartNS: 1, EndNS: 40}
	child := Span{Ref: Ref{"trace", "child"}, ParentID: "parent", RecordID: "left", StartNS: 2, EndNS: 30, Links: []Ref{{"trace", "parent"}, {"trace", "missing"}}}
	graph := combine(RuntimeEvidence{Records: records}, []Span{parent, child, child})
	for _, edge := range []Edge{
		{"runtime_wait|record:left|record:shared", "record:left", "record:shared", "runtime_wait", "bbolt"},
		{"runtime_wait|record:right|record:shared", "record:right", "record:shared", "runtime_wait", "bbolt"},
		{"runtime_wait|record:shared|record:left", "record:shared", "record:left", "runtime_wait", "bbolt"},
		{"runtime_wait|record:join|record:left", "record:join", "record:left", "runtime_wait", "bbolt"},
		{"runtime_wait|record:join|record:right", "record:join", "record:right", "runtime_wait", "bbolt"},
		{"span_parent|span:trace:parent|span:trace:child", "span:trace:parent", "span:trace:child", "span_parent", "otel"},
		{"span_link|span:trace:child|span:trace:parent", "span:trace:child", "span:trace:parent", "span_link", "otel"},
		{"correlation|span:trace:child|record:left", "span:trace:child", "record:left", "correlation", "otel_claim"},
	} {
		count := 0
		for _, candidate := range graph.Edges {
			if candidate == edge {
				count++
			}
		}
		if count != 1 {
			t.Errorf("expected exactly one edge, got %d: %+v", count, edge)
		}
	}
	if len(graph.Nodes) != 7 {
		t.Fatal("duplicate span node")
	}
	if !slices.Contains(graph.Issues, Issue{"missing_runtime_wait", "record:join", "record:missing"}) ||
		!slices.Contains(graph.Issues, Issue{"missing_span_link", "span:trace:child", "span:trace:missing"}) {
		t.Fatal("missing evidence was not reported")
	}
	slices.Reverse(records)
	if !reflect.DeepEqual(graph, combine(RuntimeEvidence{Records: records}, []Span{child, parent})) {
		t.Fatal("graph changed with delivery order")
	}
}

func TestGraphConflictsAndLateArrival(t *testing.T) {
	records := []Record{{ID: "a", Parent: "b", AtMS: 3, Sequence: 1}, {ID: "b", Parent: "a", AtMS: 2, Sequence: 2}}
	s := Span{Ref: Ref{"trace", "early"}, ParentID: "late", StartNS: 2, EndNS: 4}
	changed := s
	changed.EndNS = 5
	before := combine(RuntimeEvidence{Records: records}, []Span{s, changed})
	if slices.ContainsFunc(before.Edges, func(edge Edge) bool { return edge.Kind == "runtime_parent" }) {
		t.Fatal("cyclic parent edge was retained")
	}
	for _, issue := range []Issue{
		{"invalid_parent_cycle", "record:a", "record:b"},
		{"invalid_parent_cycle", "record:b", "record:a"},
		{"conflicting_span_identity", "span:trace:early", ""},
		{"runtime_sequence_time_conflict", "record:b", "record:a"},
		{"missing_span_parent", "span:trace:early", "span:trace:late"},
	} {
		if !slices.Contains(before.Issues, issue) {
			t.Errorf("missing issue %+v", issue)
		}
	}
	late := Span{Ref: Ref{"trace", "late"}, StartNS: 3, EndNS: 6}
	after := combine(RuntimeEvidence{Records: records}, []Span{late, changed, s})
	if slices.Contains(after.Issues, Issue{"missing_span_parent", "span:trace:early", "span:trace:late"}) ||
		!slices.Contains(after.Issues, Issue{"span_parent_start_order", "span:trace:early", "span:trace:late"}) {
		t.Fatal("late parent did not replace missing-evidence indicator")
	}
	if !reflect.DeepEqual(after, combine(RuntimeEvidence{Records: records}, []Span{s, changed, late})) {
		t.Fatal("conflicting duplicates depend on arrival order")
	}
}
