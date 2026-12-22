package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"time"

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
	start := clock.now()
	sequence := 0
	makeRecord := func(id, kind, label, layer string) Record {
		sequence++
		return Record{ID: id, Run: run, Kind: kind, Label: label, Layer: layer,
			Source: "helpdesk", Sequence: sequence, At: clock.now().UnixMilli()}
	}
	save := func(rows ...Record) error {
		return db.Update(func(tx *bolt.Tx) error {
			for _, row := range rows {
				if err := putRecord(tx, row); err != nil {
					return err
				}
			}
			return nil
		})
	}

	root := makeRecord("incident", "operation.started", "Triage ticket", "entry")
	if err := db.Update(func(tx *bolt.Tx) error {
		tickets := tx.Bucket(ticketsBucket)
		if tickets.Get([]byte(run)) != nil {
			return errors.New("run already exists")
		}
		if err := tickets.Put([]byte(run), []byte{initialVersion}); err != nil {
			return err
		}
		return putRecord(tx, root)
	}); err != nil {
		return err
	}

	service := makeRecord("shared-mcp", "dependency", "Ticket lookup service", "tool")
	triage := makeRecord("triage", "operation.started", "Triage agent", "agent")
	routing := makeRecord("routing", "operation.started", "Routing agent", "agent")
	triage.Parent, routing.Parent = root.ID, root.ID
	triage.WaitFor, routing.WaitFor = []string{service.ID}, []string{service.ID}
	first := makeRecord("lookup-1", "operation.started", "Lookup · attempt 1", "tool")
	first.Operation, first.Parent, first.WaitFor = "ticket-lookup", triage.ID, []string{service.ID}
	secondBranch := makeRecord("routing-lookup", "operation.started", "Routing lookup", "tool")
	secondBranch.Parent, secondBranch.WaitFor = routing.ID, []string{service.ID}
	if err := save(service, triage, routing, first, secondBranch); err != nil {
		return err
	}

	if err := clock.wait(ctx, 280*time.Millisecond); err != nil {
		return err
	}
	routeDone := makeRecord("routing-finished", "operation.finished", "Routing lookup completed", "tool")
	routeDone.Operation, routeDone.Parent = secondBranch.ID, secondBranch.ID
	if err := save(routeDone); err != nil {
		return err
	}
	if err := clock.wait(ctx, 440*time.Millisecond); err != nil {
		return err
	}
	failed := makeRecord("lookup-timeout", "operation.finished", "Lookup timed out", "tool")
	failed.Operation, failed.Parent, failed.Failed = first.Operation, first.ID, true
	retry := makeRecord("lookup-retry", "retry.scheduled", "Retry scheduled", "tool")
	retry.Operation, retry.Parent = first.Operation, failed.ID
	if err := save(failed, retry); err != nil {
		return err
	}
	if err := clock.wait(ctx, 160*time.Millisecond); err != nil {
		return err
	}
	attempt := makeRecord("lookup-2", "operation.started", "Lookup · attempt 2", "tool")
	attempt.Operation, attempt.Parent, attempt.WaitFor = first.Operation, retry.ID, []string{service.ID}
	if err := save(attempt); err != nil {
		return err
	}
	if err := clock.wait(ctx, 240*time.Millisecond); err != nil {
		return err
	}
	done := makeRecord("lookup-finished", "operation.finished", "Lookup completed", "tool")
	done.Operation, done.Parent = attempt.Operation, attempt.ID
	join := makeRecord("join", "operation.finished", "Agent results joined", "agent")
	join.Parent, join.WaitFor = root.ID, []string{done.ID, routeDone.ID}
	requested := makeRecord("write-request", "mutation.requested", "Update ticket assignment", "tool")
	requested.Parent, requested.Resource, requested.Operation = join.ID, ticketReference, "assign-ticket"
	if err := save(done, join, requested); err != nil {
		return err
	}

	// Check elapsed monotonic time at the mutation boundary, independently of trace delivery.
	decision := makeRecord("write-decision", "policy.evaluated", "Ticket write deadline", "tool")
	elapsed := clock.now().Sub(start)
	decision.Parent, decision.Resource, decision.Operation = requested.ID, ticketReference, requested.Operation
	decision.Elapsed, decision.Deadline = elapsed.Milliseconds(), deadline.Milliseconds()
	if elapsed >= deadline {
		decision.Decision = "denied"
		return save(decision)
	}
	decision.Decision = "allowed"

	// The synthetic write and its evidence commit in the same transaction.
	return db.Update(func(tx *bolt.Tx) error {
		tickets := tx.Bucket(ticketsBucket)
		current := tickets.Get([]byte(run))
		if len(current) != 1 || current[0] != initialVersion {
			return fmt.Errorf("ticket %s has an unexpected version", ticketReference)
		}
		dispatched := makeRecord("write-dispatch", "operation.dispatched", "Ticket write dispatched", "tool")
		dispatched.Parent, dispatched.Resource, dispatched.Operation = decision.ID, ticketReference, requested.Operation
		committed := makeRecord("write-commit", "mutation.committed", "Ticket assignment updated", "database")
		committed.Parent, committed.Resource, committed.Operation = dispatched.ID, ticketReference, requested.Operation
		committed.Version = initialVersion + 1
		if err := tickets.Put([]byte(run), []byte{byte(committed.Version)}); err != nil {
			return err
		}
		for _, row := range []Record{decision, dispatched, committed} {
			if err := putRecord(tx, row); err != nil {
				return err
			}
		}
		return nil
	})
}

func ticketVersion(db *bolt.DB, run string) (int, error) {
	version := 0
	err := db.View(func(tx *bolt.Tx) error {
		value := tx.Bucket(ticketsBucket).Get([]byte(run))
		if len(value) != 1 {
			return errors.New("ticket not found")
		}
		version = int(value[0])
		return nil
	})
	return version, err
}
