// Package replay reconstructs saved incidents without access to mutation tools.
package replay

import (
	"context"
	"encoding/hex"
	"errors"
	"strings"
)

const MaxEvidence = 20000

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

type RuntimeReader interface {
	Incident(context.Context, string) (RuntimeEvidence, error)
	RunIDs(context.Context, string, int) ([]string, error)
}

type SpanReader interface {
	ByRun(context.Context, string) ([]Span, error)
	ByTrace(context.Context, string) ([]Span, error)
}

func ValidID(value string, size int) bool {
	if len(value) != 2*size || strings.ToLower(value) != value || strings.Trim(value, "0") == "" {
		return false
	}
	_, err := hex.DecodeString(value)
	return err == nil
}
