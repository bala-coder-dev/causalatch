package replay

import (
	"cmp"
	"slices"
)

type Stage struct {
	Name       string `json:"name"`
	Evidence   string `json:"evidence"`
	Decision   string `json:"decision,omitempty"`
	Failed     bool   `json:"failed,omitempty"`
	Version    int    `json:"version,omitempty"`
	ElapsedMS  int64  `json:"elapsedMs,omitempty"`
	DeadlineMS int64  `json:"deadlineMs,omitempty"`
}

type Mutation struct {
	Request  string   `json:"request"`
	Outcome  string   `json:"outcome"`
	Stages   []Stage  `json:"stages"`
	Verified bool     `json:"verified"`
	Missing  []string `json:"missing"`
}

const VerificationRecordID = "verified"

// MutationProof describes what the authoritative snapshot permits for one
// request. Eligible means that an independent check can be recorded now.
type MutationProof struct {
	RequestID string
	Commit    Record
	Verified  bool
	Eligible  bool
	Missing   []string
}

type terminalEvidence struct {
	record Record
	count  int
}

func (t *terminalEvidence) observe(r Record) {
	switch r.Kind {
	case "incident.completed", "incident.denied", "incident.cancelled", "incident.failed":
		t.record = r
		t.count++
		if r.ID != "terminal" || (r.Failed && (r.Kind == "incident.completed" || r.Kind == "incident.denied")) {
			t.count++
		}
	default:
		if r.ID == "terminal" {
			t.count += 2
		}
	}
}

func (t terminalEvidence) selectRecord(conflict bool) Record {
	if conflict || t.count != 1 {
		return Record{}
	}
	return t.record
}

func ProveMutation(runtime RuntimeEvidence, requestID string) MutationProof {
	var terminal terminalEvidence
	for _, r := range runtime.Records {
		terminal.observe(r)
	}
	runtime.Conflict = runtime.Conflict || terminal.count > 1
	proof := MutationProof{RequestID: requestID}
	verifyMutations(runtime, terminal.selectRecord(runtime.Conflict), &Graph{}, &proof)
	return proof
}

func verifyMutations(runtime RuntimeEvidence, terminal Record, graph *Graph, proof *MutationProof) []Mutation {
	children := map[string][]Record{}
	requests := []Record{}
	seeded := 0
	var seed Record
	conflictingSeed := false
	canonicalOccupied := false
	var decisions, dispatches, executions, commits, verifications, rollbacks int
	for _, r := range runtime.Records {
		if r.Kind == "mutation.requested" {
			requests = append(requests, r)
		}
		if r.Kind == "state.seeded" {
			conflictingSeed = conflictingSeed || seeded != 0 || r.Version <= 0 || r.Failed
			seeded = r.Version
			seed = r
		}
		canonicalOccupied = canonicalOccupied || r.ID == VerificationRecordID
		switch r.Kind {
		case "policy.evaluated":
			decisions++
		case "operation.dispatched":
			dispatches++
		case "operation.executed":
			executions++
		case "mutation.committed":
			commits++
		case "mutation.verified":
			verifications++
		case "mutation.rolled_back":
			rollbacks++
		}
		children[r.Parent] = append(children[r.Parent], r)
	}
	slices.SortFunc(requests, func(a, b Record) int { return cmp.Or(cmp.Compare(a.Sequence, b.Sequence), cmp.Compare(a.ID, b.ID)) })
	results := make([]Mutation, 0, len(requests))
	if conflictingSeed {
		graph.Issues = append(graph.Issues, Issue{Code: "conflicting_seed_versions"})
	}
	// The runtime admits one ticket mutation per run. Extra write evidence
	// cannot be attributed to a later transaction in this model.
	conflictingWrites := len(requests) > 1 || decisions > 1 || dispatches > 1 || executions > 1 ||
		commits+rollbacks > 1 || verifications > 1 || verifications > commits ||
		(len(requests) == 0 && commits+rollbacks != 0)
	if conflictingWrites {
		graph.Issues = append(graph.Issues, Issue{Code: "conflicting_mutation_records"})
	}
	for _, request := range requests {
		m := Mutation{Request: recordNode(request.ID), Outcome: "UNKNOWN", Stages: []Stage{{Name: "requested", Evidence: recordNode(request.ID)}}, Missing: []string{}}
		previous := request
		broken := false
		ordered := request.Sequence > 0
		var commit Record
		eligible := false
		step := func(name string, kinds ...string) (Record, bool) {
			var candidate Record
			count := 0
			for _, child := range children[previous.ID] {
				if !slices.Contains(kinds, child.Kind) {
					continue
				}
				if child.Operation != request.Operation || child.Resource != request.Resource ||
					(previous.Sequence > 0 && child.Sequence > 0 && previous.Sequence >= child.Sequence) {
					broken = true
					continue
				}
				candidate = child
				count++
			}
			if count != 1 || broken || candidate.Failed && name != "executed" && candidate.Kind != "mutation.rolled_back" {
				m.Missing = append(m.Missing, name)
				if count > 1 || broken {
					graph.Issues = append(graph.Issues, Issue{"conflicting_mutation_evidence", recordNode(previous.ID), ""})
					broken = true
				}
				return Record{}, false
			}
			source, target := recordNode(previous.ID), recordNode(candidate.ID)
			graph.Edges = append(graph.Edges, Edge{"mutation_evidence|" + source + "|" + target, source, target, "mutation_evidence", "bbolt"})
			previous = candidate
			ordered = ordered && candidate.Sequence > 0
			stage := Stage{Name: name, Evidence: target, Failed: candidate.Failed, Version: candidate.Version, ElapsedMS: candidate.ElapsedMS, DeadlineMS: candidate.DeadlineMS}
			if slices.Contains([]string{"allowed", "denied"}, candidate.Decision) {
				stage.Decision = candidate.Decision
			}
			if candidate.Kind == "mutation.rolled_back" {
				stage.Name = "rolled_back"
			}
			m.Stages = append(m.Stages, stage)
			return candidate, true
		}
		decision, ok := step("authorization", "policy.evaluated")
		switch {
		case !ok:
		case decision.Decision == "allowed" && decision.DeadlineMS > 0 && decision.ElapsedMS > decision.DeadlineMS:
			// Equal millisecond fields can represent a sub-millisecond margin.
			graph.Issues = append(graph.Issues, Issue{"approval_after_deadline", recordNode(decision.ID), ""})
		case decision.Decision == "denied":
			if len(children[decision.ID]) == 0 && dispatches+executions+commits+rollbacks == 0 {
				m.Outcome = "REJECTED_BEFORE_DISPATCH"
			} else {
				graph.Issues = append(graph.Issues, Issue{"evidence_after_denial", recordNode(decision.ID), ""})
			}
		case decision.Decision == "allowed":
			if _, ok := step("dispatched", "operation.dispatched"); ok {
				if execution, ok := step("executed", "operation.executed"); ok {
					if execution.Failed {
						if len(children[execution.ID]) == 0 && commits+rollbacks == 0 {
							m.Outcome = "EXECUTION_FAILED"
						} else {
							graph.Issues = append(graph.Issues, Issue{"evidence_after_failed_execution", recordNode(execution.ID), ""})
						}
					} else if result, ok := step("committed", "mutation.committed", "mutation.rolled_back"); ok {
						switch {
						case result.Kind == "mutation.rolled_back":
							if !conflictingSeed && seeded > 0 && runtime.TicketVersion != nil && *runtime.TicketVersion == seeded {
								m.Outcome = "ROLLED_BACK"
							} else {
								m.Missing = append(m.Missing, "unchanged_ticket_version")
							}
						case result.Version > 0:
							commit = result
							if conflictingSeed || seeded <= 0 || result.Version-seeded != 1 ||
								(seed.Resource != "" && seed.Resource != request.Resource) ||
								seed.Sequence <= 0 || seed.Sequence >= request.Sequence {
								m.Missing = append(m.Missing, "valid_seed_to_commit_transition")
							}
							if runtime.TicketVersion == nil || *runtime.TicketVersion != result.Version {
								m.Missing = append(m.Missing, "matching_current_ticket_version")
							}
							consistentTerminal := terminal.Kind != "incident.denied" &&
								(terminal.Kind == "" || terminal.Sequence > result.Sequence) &&
								((terminal.Kind != "incident.failed" && terminal.Kind != "incident.cancelled") || terminal.Failed)
							if !consistentTerminal {
								m.Missing = append(m.Missing, "consistent_terminal_outcome")
							}
							if request.Operation == "" || request.Resource == "" {
								m.Missing = append(m.Missing, "mutation_identity")
							}
							if !ordered {
								m.Missing = append(m.Missing, "ordered_mutation_evidence")
							}
							eligible = len(m.Missing) == 0 && !canonicalOccupied && verifications == 0 &&
								terminal.Kind != "incident.completed"
							if verified, ok := step("verified", "mutation.verified"); ok {
								if verified.ID != VerificationRecordID || verified.Sequence <= result.Sequence || verified.AtMS <= 0 {
									m.Missing = append(m.Missing, "canonical_verification")
								}
								if verified.Version != result.Version {
									m.Missing = append(m.Missing, "matching_verification_version")
									graph.Issues = append(graph.Issues, Issue{"verification_version_mismatch", recordNode(verified.ID), recordNode(result.ID)})
								}
								if consistentTerminal && terminal.Kind == "incident.completed" &&
									terminal.Sequence > 0 && terminal.Sequence <= verified.Sequence {
									m.Missing = append(m.Missing, "consistent_terminal_outcome")
								}
								if len(m.Missing) == 0 {
									m.Outcome, m.Verified = "COMMITTED", true
								}
							} else if consistentTerminal && terminal.Kind == "incident.completed" {
								m.Missing = append(m.Missing, "consistent_terminal_outcome")
							}
							if !m.Verified && canonicalOccupied && verifications == 0 {
								m.Missing = append(m.Missing, "canonical_verification")
							}
						default:
							graph.Issues = append(graph.Issues, Issue{"invalid_commit_version", recordNode(result.ID), ""})
						}
					} else if !broken && commits+rollbacks == 0 && !conflictingSeed && terminal.Kind == "incident.failed" && seeded > 0 && runtime.TicketVersion != nil && *runtime.TicketVersion == seeded {
						m.Outcome = "EXECUTED_NOT_COMMITTED"
					}
				}
			}
		default:
			m.Missing = append(m.Missing, "valid_authorization_decision")
		}
		if runtime.Conflict || conflictingWrites || request.Failed {
			m.Outcome = "UNKNOWN"
			m.Verified = false
			eligible = false
		}
		if proof != nil && proof.RequestID == request.ID {
			proof.Commit, proof.Verified, proof.Eligible, proof.Missing = commit, m.Verified, eligible, m.Missing
		}
		results = append(results, m)
	}
	return results
}
