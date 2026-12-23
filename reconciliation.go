package main

import (
	"context"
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
	if err := ctx.Err(); err != nil {
		return false, err
	}
	for _, name := range [][]byte{recordsBucket, ticketsBucket, runsBucket, conflictsBucket} {
		if tx.Bucket(name) == nil {
			return false, errors.New("incomplete runtime evidence database")
		}
	}
	evidence, err := readRuntimeEvidence(ctx, tx, result.RunID)
	if errors.Is(err, replay.ErrNotFound) {
		result.Reason = "run_not_found"
		return false, nil
	}
	if err != nil {
		return false, err
	}
	proof := replay.ProveMutation(evidence, result.RequestID)
	if proof.Verified {
		result.Status = reconciliationAlreadyVerified
		return false, nil
	}
	if !proof.Eligible {
		result.Reason = "insufficient_or_contradictory_evidence"
		return false, nil
	}
	bucket := tx.Bucket(recordsBucket).Bucket([]byte(result.RunID))
	key := []byte(replay.VerificationRecordID)
	if bucket.Get(key) != nil || bucket.Bucket(key) != nil {
		result.Reason = "canonical_verification_occupied"
		return false, nil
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
	return true, putRecord(tx, Record{
		Run: result.RunID, ID: replay.VerificationRecordID, Kind: "mutation.verified",
		Parent: proof.Commit.ID, Resource: proof.Commit.Resource, Operation: proof.Commit.Operation,
		Version: *evidence.TicketVersion, At: at, Sequence: sequence + 1,
		Label: "Ticket version confirmed during reconciliation", Layer: "database", Source: "reconciliation",
	})
}
