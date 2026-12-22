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

func (e Engine) Replay(ctx context.Context, id string) (Investigation, error) {
	if !ValidID(id, 16) {
		return Investigation{}, ErrNotFound
	}
	runtime, err := e.Runtime.Incident(ctx, id)
	runtimeFound := err == nil
	if !runtimeFound && !errors.Is(err, ErrNotFound) {
		return Investigation{}, err
	}
	var spans []Span
	telemetry := "disabled"
	if e.Telemetry != nil {
		spans, err = e.Telemetry.ByRun(ctx, id)
		if errors.Is(err, ErrLimit) {
			return Investigation{}, err
		}
		if err != nil {
			if ctx.Err() != nil {
				return Investigation{}, ctx.Err()
			}
			if !runtimeFound {
				return Investigation{}, ErrUnavailable
			}
			telemetry = "unavailable"
		} else if len(spans) == 0 {
			telemetry = "missing"
		} else {
			telemetry = "present"
		}
	}
	if !runtimeFound && len(spans) == 0 {
		return Investigation{}, ErrNotFound
	}
	if err := ctx.Err(); err != nil {
		return Investigation{}, err
	}
	return project(id, runtime, spans, runtimeFound, telemetry), nil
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
		explanation.Complete = true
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
	if len(graph.Edges) > previousEdges {
		slices.SortFunc(graph.Edges, func(a, b Edge) int { return cmp.Compare(a.ID, b.ID) })
	}
	slices.SortFunc(graph.Issues, func(a, b Issue) int {
		return cmp.Or(cmp.Compare(a.Code, b.Code), cmp.Compare(a.Node, b.Node), cmp.Compare(a.Related, b.Related))
	})
	explanation.Issues = graph.Issues
	return Investigation{id, runtime.TicketVersion, graph, explanation}
}
