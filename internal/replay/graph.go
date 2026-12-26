package replay

import (
	"cmp"
	"encoding/json"
	"slices"
	"strconv"
)

type Node struct {
	ID       string `json:"id"`
	Kind     string `json:"kind"`
	Source   string `json:"source"`
	StartNS  string `json:"startNs"`
	EndNS    string `json:"endNs"`
	Sequence int    `json:"sequence,omitempty"`
	Failed   bool   `json:"failed,omitempty"`
}

type Edge struct {
	ID     string `json:"id"`
	From   string `json:"from"`
	To     string `json:"to"`
	Kind   string `json:"kind"`
	Source string `json:"source"`
}

func compareEdge(a, b Edge) int {
	if order := cmp.Compare(a.ID, b.ID); order != 0 {
		return order
	}
	return cmp.Or(cmp.Compare(a.From, b.From), cmp.Compare(a.To, b.To))
}

type Issue struct {
	Code    string `json:"code"`
	Node    string `json:"node,omitempty"`
	Related string `json:"related,omitempty"`
}

type Graph struct {
	Nodes  []Node  `json:"nodes"`
	Edges  []Edge  `json:"edges"`
	Issues []Issue `json:"issues"`
}

type timedNode struct {
	Node
	at uint64
}

type endpoint struct {
	id     string
	offset int // one-based, or zero for an unresolved node
}

func point(node Node, at, end uint64) timedNode {
	node.StartNS = strconv.FormatUint(at, 10)
	node.EndNS = strconv.FormatUint(end, 10)
	return timedNode{node, at}
}

func recordNode(id string) string { return "record:" + id }
func spanNode(ref Ref) string     { return "span:" + ref.TraceID + ":" + ref.SpanID }

func recordTime(ms int64) uint64 {
	if ms <= 0 || uint64(ms) > ^uint64(0)/1000000 {
		return 0
	}
	return uint64(ms) * 1000000
}

func combine(runtime RuntimeEvidence, spans []Span) Graph {
	graph := Graph{Nodes: []Node{}, Edges: []Edge{}, Issues: []Issue{}}
	capacity := len(runtime.Records) + len(spans)
	list := make([]timedNode, 0, capacity)
	recordNodes := make(map[string]int, len(runtime.Records))
	records := make(map[string]Record, len(runtime.Records))
	for _, r := range runtime.Records {
		id := recordNode(r.ID)
		t := recordTime(r.AtMS)
		records[r.ID] = r
		list = append(list, point(Node{ID: id, Kind: r.Kind, Source: "bbolt", Sequence: r.Sequence, Failed: r.Failed}, t, t))
		recordNodes[r.ID] = len(list)
		if t == 0 {
			graph.Issues = append(graph.Issues, Issue{"invalid_runtime_timestamp", id, ""})
		}
	}
	spanStart := len(list)
	spanNodes := make(map[Ref]int, len(spans))
	spanTraces := make(map[string]struct{})
	accepted := make([]int, 0, len(spans))
	for i, s := range spans {
		// Conflicting repeated identities are reduced to a canonical payload.
		// ClickHouse normally resolves duplicate immutable spans before this step.
		if found := spanNodes[s.Ref]; found != 0 {
			offset := found - 1
			a, _ := json.Marshal(spans[accepted[offset-spanStart]])
			b, _ := json.Marshal(s)
			if string(a) == string(b) {
				continue
			}
			graph.Issues = append(graph.Issues, Issue{"conflicting_span_identity", list[offset].ID, ""})
			if string(b) < string(a) {
				accepted[offset-spanStart] = i
			}
			continue
		}
		list = append(list, timedNode{Node: Node{ID: spanNode(s.Ref)}})
		spanNodes[s.Ref] = len(list)
		spanTraces[s.TraceID] = struct{}{}
		accepted = append(accepted, i)
	}
	for slot, i := range accepted {
		s := spans[i]
		offset := spanStart + slot
		id := list[offset].ID
		list[offset] = point(Node{ID: id, Kind: s.Operation, Source: "otel", Failed: s.Status == 2}, s.StartNS, s.EndNS)
		if s.StartNS == 0 || s.EndNS < s.StartNS {
			graph.Issues = append(graph.Issues, Issue{"invalid_span_timestamp", id, ""})
		}
	}
	edgeCapacity := 0
	for _, r := range records {
		edgeCapacity += len(r.WaitFor)
		if r.Parent != "" {
			edgeCapacity++
		}
	}
	for _, i := range accepted {
		s := &spans[i]
		edgeCapacity += len(s.Links)
		if s.ParentID != "" {
			edgeCapacity++
		}
		if s.RecordID != "" {
			edgeCapacity++
		}
	}
	graph.Edges = make([]Edge, 0, edgeCapacity)
	connect := func(from, to endpoint, kind, source string) {
		if from.offset == 0 {
			graph.Issues = append(graph.Issues, Issue{"missing_" + kind, to.id, from.id})
			return
		}
		if to.offset == 0 {
			graph.Issues = append(graph.Issues, Issue{"missing_" + kind, from.id, to.id})
			return
		}
		id := kind + "|" + from.id + "|" + to.id
		graph.Edges = append(graph.Edges, Edge{id, from.id, to.id, kind, source})
	}
	parents := make([]int, len(list))
	// Reuse the node's owned ID for existing targets. Only unresolved targets
	// need a new ID to describe the missing relationship.
	resolveSpan := func(ref Ref) endpoint {
		if offset := spanNodes[ref]; offset != 0 {
			return endpoint{list[offset-1].ID, offset}
		}
		return endpoint{id: spanNode(ref)}
	}
	resolveRecord := func(ref string) endpoint {
		if offset := recordNodes[ref]; offset != 0 {
			return endpoint{list[offset-1].ID, offset}
		}
		return endpoint{id: recordNode(ref)}
	}
	matched := map[string]bool{}
	for _, r := range records {
		node := resolveRecord(r.ID)
		if r.Parent != "" {
			parent := resolveRecord(r.Parent)
			connect(parent, node, "runtime_parent", "bbolt")
			parents[node.offset-1] = parent.offset
			if parent.offset != 0 {
				p := &list[parent.offset-1]
				if p.at > list[node.offset-1].at || (p.Sequence > 0 && r.Sequence > 0 && p.Sequence >= r.Sequence) {
					graph.Issues = append(graph.Issues, Issue{"runtime_parent_order", node.id, parent.id})
				}
			}
		}
		for _, dep := range r.WaitFor {
			connect(node, resolveRecord(dep), "runtime_wait", "bbolt")
		}
	}
	for slot, i := range accepted {
		s := spans[i]
		offset := spanStart + slot
		node := endpoint{list[offset].ID, offset + 1}
		if s.ParentID != "" {
			parent := resolveSpan(Ref{s.TraceID, s.ParentID})
			parents[offset] = parent.offset
			connect(parent, node, "span_parent", "otel")
			if parent.offset != 0 && list[parent.offset-1].at > s.StartNS {
				graph.Issues = append(graph.Issues, Issue{"span_parent_start_order", node.id, parent.id})
			}
		}
		for _, link := range s.Links {
			target := resolveSpan(link)
			if target.offset == 0 {
				// Replay reads one run. Links to traces outside that snapshot
				// are useful references without requiring another trace read.
				if _, inSnapshot := spanTraces[link.TraceID]; !inSnapshot {
					graph.Issues = append(graph.Issues, Issue{"missing_external_span_link", node.id, target.id})
					continue
				}
			}
			connect(node, target, "span_link", "otel")
		}
		if s.RecordID != "" {
			connect(node, resolveRecord(s.RecordID), "correlation", "otel_claim")
			matched[s.RecordID] = true
		}
	}
	for id := range records {
		if !matched[id] {
			graph.Issues = append(graph.Issues, Issue{"unmatched_runtime_record", recordNode(id), ""})
		}
	}
	ordered := slices.Clone(runtime.Records)
	slices.SortFunc(ordered, func(a, b Record) int { return cmp.Or(cmp.Compare(a.Sequence, b.Sequence), cmp.Compare(a.ID, b.ID)) })
	for i := 1; i < len(ordered); i++ {
		a, b := ordered[i-1], ordered[i]
		if a.Sequence > 0 && b.Sequence > 0 && (a.Sequence == b.Sequence || a.AtMS > b.AtMS) {
			graph.Issues = append(graph.Issues, Issue{"runtime_sequence_time_conflict", recordNode(b.ID), recordNode(a.ID)})
		}
	}
	if cycles := parentCycles(parents); len(cycles) > 0 {
		cyclic := make(map[string]bool, len(cycles))
		for _, offset := range cycles {
			id := list[offset].ID
			cyclic[id] = true
			graph.Issues = append(graph.Issues, Issue{"invalid_parent_cycle", id, list[parents[offset]-1].ID})
		}
		graph.Edges = slices.DeleteFunc(graph.Edges, func(edge Edge) bool {
			return (edge.Kind == "runtime_parent" || edge.Kind == "span_parent") && cyclic[edge.To]
		})
	}
	// Sort indexes so chronological ordering moves integers instead of full nodes.
	order := make([]int, len(list))
	for i := range order {
		order[i] = i
	}
	slices.SortFunc(order, func(i, j int) int {
		a, b := &list[i], &list[j]
		return cmp.Or(cmp.Compare(a.at, b.at), cmp.Compare(a.Source, b.Source), cmp.Compare(a.Sequence, b.Sequence), cmp.Compare(a.ID, b.ID))
	})
	graph.Nodes = make([]Node, 0, len(order))
	for _, i := range order {
		graph.Nodes = append(graph.Nodes, list[i].Node)
	}
	slices.SortFunc(graph.Edges, compareEdge)
	graph.Edges = slices.CompactFunc(graph.Edges, func(a, b Edge) bool { return a == b })
	slices.SortFunc(graph.Issues, func(a, b Issue) int {
		return cmp.Or(cmp.Compare(a.Code, b.Code), cmp.Compare(a.Node, b.Node), cmp.Compare(a.Related, b.Related))
	})
	graph.Issues = slices.Compact(graph.Issues)
	return graph
}

// parents holds one-based node offsets. Zero means no resolved parent.
// Returned cycle members are zero-based offsets. Only parent edges are checked.
func parentCycles(parents []int) []int {
	const (
		visiting = 1
		visited  = 2
	)
	state := make([]uint8, len(parents)+1)
	var cycles []int
	for i, parent := range parents {
		if parent == 0 {
			continue
		}
		start := i + 1
		id := start
		for id != 0 && state[id] == 0 {
			state[id] = visiting
			id = parents[id-1]
		}
		if id != 0 && state[id] == visiting {
			cycles = append(cycles, id-1)
			for next := parents[id-1]; next != id; next = parents[next-1] {
				cycles = append(cycles, next-1)
			}
		}
		// After each walk all temporary visiting marks are cleared.
		for id = start; id != 0 && state[id] == visiting; id = parents[id-1] {
			state[id] = visited
		}
	}
	return cycles
}
