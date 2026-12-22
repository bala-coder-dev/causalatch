package replay

import "strconv"

type Summary struct {
	RunID    string `json:"runId"`
	Summary  string `json:"summary"`
	Outcome  string `json:"outcome"`
	Complete bool   `json:"complete"`
	StartNS  string `json:"startNs"`
	EndNS    string `json:"endNs"`
	Spans    int    `json:"spans"`
	Events   int    `json:"events"`
	Verified int    `json:"verified"`
	Rejected int    `json:"rejected"`
	Unknown  int    `json:"unknown"`
}

func summarize(view Investigation) Summary {
	e := view.Explanation
	result := Summary{RunID: view.RunID, Summary: e.Summary, Outcome: e.Outcome, Complete: e.Complete}
	var start, end uint64
	for _, node := range view.Graph.Nodes {
		switch node.Source {
		case "bbolt":
			result.Events++
		case "otel":
			result.Spans++
		}
		a, _ := strconv.ParseUint(node.StartNS, 10, 64)
		z, _ := strconv.ParseUint(node.EndNS, 10, 64)
		if a > 0 && (start == 0 || a < start) {
			start = a
		}
		if z > end {
			end = z
		}
	}
	result.StartNS = strconv.FormatUint(start, 10)
	result.EndNS = strconv.FormatUint(end, 10)
	for _, m := range e.Mutations {
		if m.Verified {
			result.Verified++
		}
		if m.Outcome == "REJECTED_BEFORE_DISPATCH" {
			result.Rejected++
		}
		if m.Outcome == "UNKNOWN" {
			result.Unknown++
		}
	}
	return result
}
