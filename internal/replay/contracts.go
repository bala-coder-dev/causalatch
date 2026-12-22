// Package replay reconstructs saved incidents without access to mutation tools.
package replay

import (
	"context"
	"errors"
)

const MaxEvidence = 20000
const MaxDependencies = 4 * MaxEvidence

var (
	ErrNotFound    = errors.New("incident not found")
	ErrLimit       = errors.New("evidence limit exceeded")
	ErrUnavailable = errors.New("evidence temporarily unavailable")
)

type Ref struct {
	TraceID string
	SpanID  string
}

type Span struct {
	Ref
	ParentID  string
	RecordID  string
	Operation string
	StartNS   uint64
	EndNS     uint64
	Status    int32
	Links     []Ref
}

type Record struct {
	ID         string
	Kind       string
	Parent     string
	Operation  string
	Resource   string
	AtMS       int64
	Sequence   int
	Failed     bool
	Decision   string
	Version    int
	ElapsedMS  int64
	DeadlineMS int64
	WaitFor    []string
}

type RuntimeEvidence struct {
	Records       []Record
	TicketVersion *int
	Conflict      bool
}

// Incident returns a caller-owned evidence snapshot. The reader must not mutate it after return.
type RuntimeReader interface {
	Incident(context.Context, string) (RuntimeEvidence, error)
	RunIDs(context.Context, string, int) ([]string, error)
}

type RunPage struct {
	IDs          []string
	Total        int
	TotalAtLeast bool
}

// SpanReader returns caller-owned snapshots. The reader must not mutate them after return.
type SpanReader interface {
	ByRun(context.Context, string) ([]Span, error)
	ByTrace(context.Context, string) ([]Span, error)
}

func ValidID(value string, size int) bool {
	if len(value) != 2*size {
		return false
	}
	nonzero := false
	for i := range len(value) {
		c := value[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
		nonzero = nonzero || c != '0'
	}
	return nonzero
}
