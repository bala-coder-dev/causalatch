package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"time"

	"causalatch/internal/replay"
	bolt "go.etcd.io/bbolt"
)

const ticketReference = "ticket-083"
const initialVersion = 1

type incidentClock struct {
	now  func() time.Time
	wait func(context.Context, time.Duration) error
}

var realClock = incidentClock{
	now: time.Now,
	wait: func(ctx context.Context, delay time.Duration) error {
		timer := time.NewTimer(delay)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timer.C:
			return nil
		}
	},
}

func newRunID() (string, error) {
	var id [16]byte
	if _, err := rand.Read(id[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(id[:]), nil
}

func runIncident(ctx context.Context, db *bolt.DB, run string, deadline time.Duration, clock incidentClock) error {
	return simulate(ctx, db, run, deadline, clock, "success")
}

func simulate(ctx context.Context, db *bolt.DB, run string, deadline time.Duration, clock incidentClock, scenario string) error {
	return simulateWithUpdates(ctx, func(_ context.Context, operation func(*bolt.Tx) error) error {
		return db.Update(operation)
	}, run, deadline, clock, scenario)
}

func simulateWithUpdates(ctx context.Context, update runtimeUpdate, run string, deadline time.Duration, clock incidentClock, scenario string) (err error) {
	if run == "" || deadline <= 0 {
		return errors.New("invalid run or deadline")
	}
	switch scenario {
	case "success", "exhausted", "tool-error", "commit-error":
	default:
		return errors.New("invalid scenario")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	start := clock.now()
	sequence := 0
	makeRecord := func(id, kind, label, layer string) Record {
		sequence++
		return Record{ID: id, Run: run, Kind: kind, Label: label, Layer: layer,
			Source: "helpdesk", Sequence: sequence, At: clock.now().UnixMilli()}
	}
	save := func(ctx context.Context, rows ...Record) error {
		return update(ctx, func(tx *bolt.Tx) error {
			if err := ctx.Err(); err != nil {
				return err
			}
			for _, row := range rows {
				if err := putRecord(tx, row); err != nil {
					return err
				}
			}
			return nil
		})
	}

	root := makeRecord("incident", "operation.started", "Triage ticket", "entry")
	if err := traceUpdate(ctx, update, run, "incident.create", func(tx *bolt.Tx) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		tickets := tx.Bucket(ticketsBucket)
		if tickets.Get([]byte(run)) != nil || tx.Bucket(recordsBucket).Bucket([]byte(run)) != nil {
			return errors.New("run already exists")
		}
		if err := tickets.Put([]byte(run), []byte{initialVersion}); err != nil {
			return err
		}
		seed := makeRecord("seed", "state.seeded", "Ticket created", "database")
		seed.Resource, seed.Version, seed.Parent = ticketReference, initialVersion, root.ID
		if err := putRecord(tx, seed); err != nil {
			return err
		}
		return putRecord(tx, root)
	}); err != nil {
		return err
	}

	// Leave partial evidence inspectable even when the caller cancels.
	outcome := "failed"
	defer func() {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			outcome = "cancelled"
		}
		terminal := makeRecord("terminal", "incident."+outcome, "Incident "+outcome, "entry")
		terminal.Parent = root.ID
		terminal.Failed = outcome == "failed" || outcome == "cancelled"
		err = errors.Join(err, save(context.WithoutCancel(ctx), terminal))
	}()
	service := makeRecord("shared-mcp", "dependency", "Ticket lookup service", "tool")
	triage := makeRecord("triage", "operation.started", "Triage agent", "agent")
	routing := makeRecord("routing", "operation.started", "Routing agent", "agent")
	triage.Parent, routing.Parent = root.ID, root.ID
	triage.WaitFor, routing.WaitFor = []string{service.ID}, []string{service.ID}
	first := makeRecord("lookup-1", "operation.started", "Lookup · attempt 1", "tool")
	first.Operation, first.Parent, first.WaitFor = "ticket-lookup", triage.ID, []string{service.ID}
	secondBranch := makeRecord("routing-lookup", "operation.started", "Routing lookup", "tool")
	secondBranch.Parent, secondBranch.WaitFor = routing.ID, []string{service.ID}
	if err := save(ctx, service, triage, routing, first, secondBranch); err != nil {
		return err
	}

	if err := clock.wait(ctx, 280*time.Millisecond); err != nil {
		return err
	}
	routeDone := makeRecord("routing-finished", "operation.finished", "Routing lookup completed", "tool")
	routeDone.Operation, routeDone.Parent = secondBranch.ID, secondBranch.ID
	if err := save(ctx, routeDone); err != nil {
		return err
	}
	if err := clock.wait(ctx, 440*time.Millisecond); err != nil {
		return err
	}
	failed := makeRecord("lookup-timeout", "operation.finished", "Lookup timed out", "tool")
	failed.Operation, failed.Parent, failed.Failed = first.Operation, first.ID, true
	retry := makeRecord("lookup-retry", "retry.scheduled", "Retry scheduled", "tool")
	retry.Operation, retry.Parent = first.Operation, failed.ID
	if err := save(ctx, failed, retry); err != nil {
		return err
	}
	if err := clock.wait(ctx, 160*time.Millisecond); err != nil {
		return err
	}
	attempt := makeRecord("lookup-2", "operation.started", "Lookup · attempt 2", "tool")
	attempt.Operation, attempt.Parent, attempt.WaitFor = first.Operation, retry.ID, []string{service.ID}
	if err := save(ctx, attempt); err != nil {
		return err
	}
	if err := traceWait(ctx, run, clock, 240*time.Millisecond); err != nil {
		return err
	}
	done := makeRecord("lookup-finished", "operation.finished", "Lookup completed", "tool")
	done.Operation, done.Parent = attempt.Operation, attempt.ID
	if scenario == "exhausted" {
		done.Failed, done.Label = true, "Lookup retry exhausted"
		return save(ctx, done)
	}
	join := makeRecord("join", "operation.finished", "Agent results joined", "agent")
	join.Parent, join.WaitFor = root.ID, []string{done.ID, routeDone.ID}
	requested := makeRecord("write-request", "mutation.requested", "Update ticket assignment", "tool")
	requested.Parent, requested.Resource, requested.Operation = join.ID, ticketReference, "assign-ticket"
	if err := save(ctx, done, join, requested); err != nil {
		return err
	}

	// The fixture records dispatch locally. Acquiring the writer
	// can take time, so evaluate the policy under the same lock as dispatch.
	decision := makeRecord("write-decision", "policy.evaluated", "Ticket write deadline", "tool")
	decision.Parent, decision.Resource, decision.Operation = requested.ID, ticketReference, requested.Operation
	if err := traceUpdate(ctx, update, run, "policy.evaluate_and_dispatch", func(tx *bolt.Tx) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		now := clock.now()
		elapsed := now.Sub(start)
		decision.At, decision.Elapsed, decision.Deadline = now.UnixMilli(), elapsed.Milliseconds(), deadline.Milliseconds()
		if elapsed >= deadline {
			decision.Decision = "denied"
			return putRecord(tx, decision)
		}
		decision.Decision = "allowed"
		if err := putRecord(tx, decision); err != nil {
			return err
		}
		dispatch := makeRecord("write-dispatch", "operation.dispatched", "Ticket write dispatched", "tool")
		dispatch.Parent, dispatch.Resource, dispatch.Operation = decision.ID, ticketReference, requested.Operation
		return putRecord(tx, dispatch)
	}); err != nil {
		return err
	}
	if decision.Decision == "denied" {
		outcome = "denied"
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	processed := makeRecord("write-execution", "operation.executed", "Assignment processed", "tool")
	processed.Parent, processed.Resource, processed.Operation = "write-dispatch", ticketReference, requested.Operation
	if scenario == "tool-error" {
		processed.Failed, processed.Label = true, "Assignment rejected"
		return save(ctx, processed)
	}
	if err := save(ctx, processed); err != nil {
		return err
	}
	committed := makeRecord("write-commit", "mutation.committed", "Ticket assignment updated", "database")
	committed.Parent, committed.Resource, committed.Operation = processed.ID, ticketReference, requested.Operation
	committed.Version = initialVersion + 1
	err = traceUpdate(ctx, update, run, "database.commit", func(tx *bolt.Tx) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		tickets := tx.Bucket(ticketsBucket)
		current := tickets.Get([]byte(run))
		if len(current) != 1 || current[0] != initialVersion {
			return fmt.Errorf("ticket %s has an unexpected version", ticketReference)
		}
		if err := tickets.Put([]byte(run), []byte{byte(committed.Version)}); err != nil {
			return err
		}
		if err := putRecord(tx, committed); err != nil {
			return err
		}
		if scenario == "commit-error" {
			return errRollback
		}
		return nil
	})
	if errors.Is(err, errRollback) {
		rollback := makeRecord("rollback", "mutation.rolled_back", "Ticket transaction rolled back", "database")
		rollback.Parent, rollback.Resource, rollback.Operation, rollback.Failed = processed.ID, ticketReference, requested.Operation, true
		return save(context.WithoutCancel(ctx), rollback)
	}
	if err != nil {
		return err
	}
	// Verify after the commit in a separate transaction, with the state read
	// and the verification record protected by the same writer lock.
	if err := traceUpdate(ctx, update, run, "database.verify", func(tx *bolt.Tx) error {
		value := tx.Bucket(ticketsBucket).Get([]byte(run))
		if len(value) != 1 || int(value[0]) != committed.Version {
			return errors.New("ticket verification failed")
		}
		verified := makeRecord(replay.VerificationRecordID, "mutation.verified", "Ticket version confirmed", "database")
		verified.Parent, verified.Resource, verified.Operation, verified.Version = committed.ID, ticketReference, requested.Operation, int(value[0])
		return putRecord(tx, verified)
	}); err != nil {
		return err
	}
	outcome = "completed"
	return nil
}

var errRollback = errors.New("simulated transaction rollback")

func ticketVersion(db *bolt.DB, run string) (int, error) {
	version := 0
	err := db.View(func(tx *bolt.Tx) error {
		tickets := tx.Bucket(ticketsBucket)
		if tickets == nil {
			return errors.New("runtime ticket storage unavailable")
		}
		value := tickets.Get([]byte(run))
		if len(value) != 1 {
			return errors.New("ticket not found")
		}
		version = int(value[0])
		return nil
	})
	return version, err
}
