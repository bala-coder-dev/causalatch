package replay

import (
	"cmp"
	"context"
	"errors"
	"slices"
)

type Explanation struct {
	Summary           string     `json:"summary"`
	Dependencies      []Edge     `json:"dependencies"`
	Outcome           string     `json:"outcome"`
	Complete          bool       `json:"complete"`
	Confidence        string     `json:"confidence"`
	RuntimeEvidence   string     `json:"runtimeEvidence"`
	TelemetryEvidence string     `json:"telemetryEvidence"`
	TerminalEvidence  string     `json:"terminalEvidence,omitempty"`
	Retries           []string   `json:"retries"`
	DeadlineDecisions []Stage    `json:"deadlineDecisions"`
	Mutations         []Mutation `json:"mutations"`
	Issues            []Issue    `json:"issues"`
}

type Investigation struct {
	RunID         string      `json:"runId"`
	TicketVersion *int        `json:"ticketVersion,omitempty"`
	Graph         Graph       `json:"graph"`
	Explanation   Explanation `json:"explanation"`
}

type Engine struct {
	Runtime   RuntimeReader
	Telemetry SpanReader
}

type evidenceSnapshot struct {
	runtime      RuntimeEvidence
	spans        []Span
	runtimeFound bool
	telemetry    string
}

func (e Engine) load(ctx context.Context, id string) (evidenceSnapshot, error) {
	if !ValidID(id, 16) {
		return evidenceSnapshot{}, ErrNotFound
	}
	runtime, err := e.Runtime.Incident(ctx, id)
	runtimeFound := err == nil
	if !runtimeFound {
		if !errors.Is(err, ErrNotFound) {
			return evidenceSnapshot{}, err
		}
		runtime = RuntimeEvidence{}
	}
	var spans []Span
	telemetry := "disabled"
	if e.Telemetry != nil {
		spans, err = e.Telemetry.ByRun(ctx, id)
		if errors.Is(err, ErrLimit) {
			return evidenceSnapshot{}, err
		}
		if err != nil {
			spans = nil
			if ctx.Err() != nil {
				return evidenceSnapshot{}, ctx.Err()
			}
			if !runtimeFound {
				return evidenceSnapshot{}, ErrUnavailable
			}
			telemetry = "unavailable"
		} else if len(spans) == 0 {
			telemetry = "missing"
		} else {
			telemetry = "present"
		}
	}
	if !runtimeFound && len(spans) == 0 {
		return evidenceSnapshot{}, ErrNotFound
	}
	if err := ctx.Err(); err != nil {
		return evidenceSnapshot{}, err
	}
	if len(runtime.Records) > MaxEvidence || len(spans) > MaxEvidence {
		return evidenceSnapshot{}, ErrLimit
	}
	remaining := MaxDependencies
	for _, record := range runtime.Records {
		remaining -= len(record.WaitFor)
		if remaining < 0 {
			return evidenceSnapshot{}, ErrLimit
		}
	}
	for _, span := range spans {
		remaining -= len(span.Links)
		if remaining < 0 {
			return evidenceSnapshot{}, ErrLimit
		}
	}
	return evidenceSnapshot{runtime, spans, runtimeFound, telemetry}, nil
}

func (e Engine) Replay(ctx context.Context, id string) (Investigation, error) {
	evidence, err := e.load(ctx, id)
	if err != nil {
		return Investigation{}, err
	}
	return evidence.project(id), ctx.Err()
}

func (e evidenceSnapshot) project(id string) Investigation {
	return project(id, e.runtime, e.spans, e.runtimeFound, e.telemetry)
}

func project(id string, runtime RuntimeEvidence, spans []Span, found bool, telemetry string) Investigation {
	graph := combine(runtime, spans)
	explanation := Explanation{Outcome: "UNKNOWN", Confidence: "unknown", RuntimeEvidence: "missing",
		TelemetryEvidence: telemetry, Retries: []string{}, DeadlineDecisions: []Stage{}}
	if found {
		explanation.RuntimeEvidence = "present"
	} else {
		graph.Issues = append(graph.Issues, Issue{Code: "missing_runtime_evidence"})
	}
	if telemetry != "present" {
		graph.Issues = append(graph.Issues, Issue{Code: "telemetry_" + telemetry})
	}
	records := make(map[string]Record)
	terminals := []Record{}
	for _, record := range runtime.Records {
		records[recordNode(record.ID)] = record
		switch record.Kind {
		case "incident.completed", "incident.denied", "incident.cancelled", "incident.failed":
			terminals = append(terminals, record)
		}
	}
	terminal := ""
	if len(terminals) == 1 && !runtime.Conflict {
		terminal = terminals[0].Kind
		explanation.Outcome = terminal
		explanation.TerminalEvidence = recordNode(terminals[0].ID)
		explanation.Complete = telemetry == "present" || telemetry == "disabled"
		explanation.Confidence = "authoritative_terminal_record"
	} else if len(terminals) > 1 || runtime.Conflict {
		graph.Issues = append(graph.Issues, Issue{Code: "conflicting_runtime_evidence"})
	} else {
		graph.Issues = append(graph.Issues, Issue{Code: "missing_terminal_record"})
	}
	for _, node := range graph.Nodes {
		if node.Source != "bbolt" {
			continue
		}
		r := records[node.ID]
		switch r.Kind {
		case "retry.scheduled":
			explanation.Retries = append(explanation.Retries, node.ID)
		case "policy.evaluated":
			d := "unknown"
			if r.Decision == "allowed" || r.Decision == "denied" {
				d = r.Decision
			}
			explanation.DeadlineDecisions = append(explanation.DeadlineDecisions, Stage{Name: "authorization", Evidence: node.ID, Decision: d, ElapsedMS: r.ElapsedMS, DeadlineMS: r.DeadlineMS})
		}
	}
	previousEdges := len(graph.Edges)
	// Multiple authoritative terminal claims are contradictory. Absence alone
	// can be the result of a crash after an independently verified write.
	runtime.Conflict = runtime.Conflict || len(terminals) > 1
	explanation.Mutations = verifyMutations(runtime, terminal, &graph)
	explanation.Summary = "Runtime evidence does not establish a terminal outcome."
	if explanation.TerminalEvidence != "" {
		explanation.Summary = "A bbolt terminal record establishes the incident outcome."
	}
	explanation.Dependencies = []Edge{}
	for _, edge := range graph.Edges {
		if edge.Kind == "runtime_wait" || edge.Kind == "span_link" {
			explanation.Dependencies = append(explanation.Dependencies, edge)
		}
	}
	// Compare the independently observed current state with the newest commit.
	var latest Record
	for _, r := range runtime.Records {
		if r.Kind == "mutation.committed" && (latest.ID == "" || r.Sequence > latest.Sequence || (r.Sequence == latest.Sequence && r.ID > latest.ID)) {
			latest = r
		}
	}
	if latest.ID != "" && (runtime.TicketVersion == nil || *runtime.TicketVersion != latest.Version) {
		explanation.Complete = false
		graph.Issues = append(graph.Issues, Issue{"current_ticket_version_mismatch", recordNode(latest.ID), ""})
	}
	for _, m := range explanation.Mutations {
		if m.Outcome == "UNKNOWN" || len(m.Missing) > 0 {
			explanation.Complete = false
			graph.Issues = append(graph.Issues, Issue{"incomplete_mutation_evidence", m.Request, ""})
		}
	}
	for _, issue := range graph.Issues {
		switch issue.Code {
		case "missing_runtime_parent", "missing_runtime_wait", "missing_span_parent", "invalid_parent_cycle", "conflicting_span_identity",
			"conflicting_seed_versions", "conflicting_mutation_records":
			explanation.Complete = false
		}
	}
	if len(graph.Edges) > previousEdges {
		slices.SortFunc(graph.Edges, compareEdge)
	}
	slices.SortFunc(graph.Issues, func(a, b Issue) int {
		return cmp.Or(cmp.Compare(a.Code, b.Code), cmp.Compare(a.Node, b.Node), cmp.Compare(a.Related, b.Related))
	})
	explanation.Issues = graph.Issues
	return Investigation{id, runtime.TicketVersion, graph, explanation}
}
