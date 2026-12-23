package main

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"time"

	"causalatch/internal/replay"
	bolt "go.etcd.io/bbolt"
)

const (
	reconciliationUnknown         = "UNKNOWN"
	reconciliationVerified        = "VERIFIED"
	reconciliationAlreadyVerified = "ALREADY_VERIFIED"
)

var errReconciliationNoWrite = errors.New("reconciliation made no change")

type reconciliationResult struct {
	RunID     string `json:"runId"`
	RequestID string `json:"requestId"`
	Status    string `json:"status"`
	Reason    string `json:"reason,omitempty"`
}

func reconcileMutation(ctx context.Context, db *bolt.DB, run, requestID string, now func() time.Time) (reconciliationResult, error) {
	result := reconciliationResult{RunID: run, RequestID: requestID, Status: reconciliationUnknown}
	if !replay.ValidID(run, 16) || requestID == "" || len(requestID) > 256 {
		return result, errors.New("invalid mutation identity")
	}
	if err := ctx.Err(); err != nil {
		return result, err
	}
	var verified bool
	err := db.Update(func(tx *bolt.Tx) error {
		var err error
		verified, err = reconcileInTransaction(ctx, tx, &result, now)
		if err != nil {
			return err
		}
		if !verified {
			return errReconciliationNoWrite
		}
		return nil
	})
	if errors.Is(err, errReconciliationNoWrite) {
		return result, nil
	}
	if err != nil {
		return result, err
	}
	if verified {
		result.Status = reconciliationVerified
	}
	return result, nil
}

// reconcileInTransaction can append verification evidence only. Its caller
// must wait for the transaction commit before reporting a new verification.
func reconcileInTransaction(ctx context.Context, tx *bolt.Tx, result *reconciliationResult, now func() time.Time) (bool, error) {
	var remaining int
	evidence, proof, err := inspectReconciliation(ctx, tx, result, &remaining)
	if err != nil || !proof.Eligible {
		return false, err
	}
	sequence := proof.Commit.Sequence
	for _, record := range evidence.Records {
		sequence = max(sequence, record.Sequence)
	}
	if sequence == math.MaxInt {
		result.Reason = "verification_sequence_exhausted"
		return false, nil
	}
	at := now().UnixMilli()
	if at <= 0 {
		return false, errors.New("invalid verification observation time")
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	row := Record{
		Run: result.RunID, ID: replay.VerificationRecordID, Kind: "mutation.verified",
		Parent: proof.Commit.ID, Resource: proof.Commit.Resource, Operation: proof.Commit.Operation,
		Version: *evidence.TicketVersion, At: at, Sequence: sequence + 1,
		Label: "Ticket version confirmed during reconciliation", Layer: "database", Source: "reconciliation",
	}
	encoded, err := json.Marshal(row)
	if err != nil {
		return false, err
	}
	if len(encoded) > remaining {
		result.Reason = "evidence_capacity"
		return false, nil
	}
	return true, putRecord(tx, row)
}

func inspectReconciliation(ctx context.Context, tx *bolt.Tx, result *reconciliationResult, remainingBytes *int) (evidence replay.RuntimeEvidence, proof replay.MutationProof, err error) {
	if err := ctx.Err(); err != nil {
		return evidence, proof, err
	}
	for _, name := range [][]byte{recordsBucket, ticketsBucket, runsBucket, conflictsBucket} {
		if tx.Bucket(name) == nil {
			return evidence, proof, errors.New("incomplete runtime evidence database")
		}
	}
	evidence, err = readRuntimeEvidence(ctx, tx, result.RunID, remainingBytes)
	if errors.Is(err, replay.ErrNotFound) {
		result.Reason = "run_not_found"
		return evidence, proof, nil
	}
	if err != nil {
		return evidence, proof, err
	}
	proof = replay.ProveMutation(evidence, result.RequestID)
	if proof.Verified {
		result.Status = reconciliationAlreadyVerified
	} else if !proof.Eligible {
		result.Reason = "insufficient_or_contradictory_evidence"
	} else if len(evidence.Records) >= replay.MaxEvidence {
		proof.Eligible = false
		result.Reason = "evidence_capacity"
	} else {
		remainingDependencies := replay.MaxDependencies
		for _, row := range evidence.Records {
			remainingDependencies -= len(row.WaitFor)
			if remainingDependencies < 0 {
				proof.Eligible = false
				result.Reason = "evidence_capacity"
				break
			}
		}
	}
	// readRuntimeEvidence rejects nested buckets, and the shared proof rejects
	// every occupied canonical key before permitting the append.
	return evidence, proof, ctx.Err()
}
