package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

func execute() error {
	mode := flag.String("deadline", "normal", "demo deadline: normal or tight")
	path := flag.String("db", filepath.Join("data", "causalatch.db"), "local evidence database")
	scenario := flag.String("scenario", "success", "success, exhausted, tool-error or commit-error")
	inspect := flag.String("inspect", "", "read an existing run by ID")
	flag.Parse()
	var deadline time.Duration
	switch *mode {
	case "normal":
		deadline = 5 * time.Second
	case "tight":
		deadline = 800 * time.Millisecond
	default:
		return fmt.Errorf("unknown deadline mode %q", *mode)
	}
	if err := os.MkdirAll(filepath.Dir(*path), 0700); err != nil {
		return err
	}
	db, err := openStore(*path)
	if err != nil {
		return err
	}
	defer db.Close()
	id := *inspect
	if id == "" {
		id, err = newRunID()
		if err != nil {
			return err
		}
		if err := simulate(context.Background(), db, id, deadline, realClock, *scenario); err != nil {
			return fmt.Errorf("run %s: %w", id, err)
		}
	}
	version, err := ticketVersion(db, id)
	if err != nil {
		return err
	}
	replay, err := snapshot(db, id)
	if err != nil {
		return err
	}
	encoder := json.NewEncoder(os.Stdout)
	encoder.SetIndent("", "  ")
	return encoder.Encode(struct {
		TicketVersion int      `json:"ticketVersion"`
		Replay        Snapshot `json:"replay"`
	}{version, replay})
}

func main() {
	if err := execute(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
