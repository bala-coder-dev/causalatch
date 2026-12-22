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
	nodes := make(map[string]int, capacity)
	list := make([]timedNode, 0, capacity)
	addNode := func(n timedNode) {
		nodes[n.ID] = len(list)
		list = append(list, n)
	}
	records := make(map[string]Record, len(runtime.Records))
	for _, r := range runtime.Records {
		id := recordNode(r.ID)
		t := recordTime(r.AtMS)
		records[r.ID] = r
		addNode(point(Node{ID: id, Kind: r.Kind, Source: "bbolt", Sequence: r.Sequence, Failed: r.Failed}, t, t))
		if t == 0 {
			graph.Issues = append(graph.Issues, Issue{"invalid_runtime_timestamp", id, ""})
		}
	}
	accepted := make(map[string]int, len(spans))
	for i, s := range spans {
		id := spanNode(s.Ref)
		// Conflicting repeated identities are reduced to a canonical payload.
		// ClickHouse normally resolves duplicate immutable spans before this step.
		if previous, ok := accepted[id]; ok {
			a, _ := json.Marshal(spans[previous])
			b, _ := json.Marshal(s)
			if string(a) == string(b) {
				continue
			}
			graph.Issues = append(graph.Issues, Issue{"conflicting_span_identity", id, ""})
			if string(a) < string(b) {
				continue
			}
		}
		accepted[id] = i
	}
	for id, i := range accepted {
		s := spans[i]
		addNode(point(Node{ID: id, Kind: s.Operation, Source: "otel", Failed: s.Status == 2}, s.StartNS, s.EndNS))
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
	connect := func(from, to, kind, source string) {
		if _, ok := nodes[from]; !ok {
			graph.Issues = append(graph.Issues, Issue{"missing_" + kind, to, from})
			return
		}
		if _, ok := nodes[to]; !ok {
			graph.Issues = append(graph.Issues, Issue{"missing_" + kind, from, to})
			return
		}
		id := kind + "|" + from + "|" + to
		graph.Edges = append(graph.Edges, Edge{id, from, to, kind, source})
	}
	parents := make(map[string]string, len(list))
	matched := map[string]bool{}
	for _, r := range records {
		id := recordNode(r.ID)
		if r.Parent != "" {
			parent := recordNode(r.Parent)
			parents[id] = parent
			connect(parent, id, "runtime_parent", "bbolt")
			if i, ok := nodes[parent]; ok && (list[i].at > list[nodes[id]].at || (list[i].Sequence > 0 && r.Sequence > 0 && list[i].Sequence >= r.Sequence)) {
				graph.Issues = append(graph.Issues, Issue{"runtime_parent_order", id, parent})
			}
		}
		for _, dep := range r.WaitFor {
			connect(id, recordNode(dep), "runtime_wait", "bbolt")
		}
	}
	for id, i := range accepted {
		s := spans[i]
		if s.ParentID != "" {
			parent := spanNode(Ref{s.TraceID, s.ParentID})
			parents[id] = parent
			connect(parent, id, "span_parent", "otel")
			if j, ok := nodes[parent]; ok && list[j].at > s.StartNS {
				graph.Issues = append(graph.Issues, Issue{"span_parent_start_order", id, parent})
			}
		}
		for _, link := range s.Links {
			connect(id, spanNode(link), "span_link", "otel")
		}
		if s.RecordID != "" {
			connect(id, recordNode(s.RecordID), "correlation", "otel_claim")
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
		for _, id := range cycles {
			cyclic[id] = true
			graph.Issues = append(graph.Issues, Issue{"invalid_parent_cycle", id, parents[id]})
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

// Only parent edges have an acyclic structure. Wait and link edges can retain
// cycles as recorded, including cycles through records whose parentage is valid.
func parentCycles(parents map[string]string) []string {
	const (
		visiting = 1
		visited  = 2
	)
	state := make(map[string]uint8, len(parents))
	var cycles []string
	for start := range parents {
		id := start
		for id != "" && state[id] == 0 {
			state[id] = visiting
			id = parents[id]
		}
		if id != "" && state[id] == visiting {
			cycles = append(cycles, id)
			for next := parents[id]; next != id; next = parents[next] {
				cycles = append(cycles, next)
			}
		}
		// After each walk all temporary visiting marks are cleared.
		for id = start; id != "" && state[id] == visiting; id = parents[id] {
			state[id] = visited
		}
	}
	return cycles
}
