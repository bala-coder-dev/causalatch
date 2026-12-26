package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"

	"causalatch/internal/operatorauth"
)

func runOperatorAuth(args []string) error {
	if len(args) == 0 {
		return errors.New("operator-auth requires init, serve, create, rotate, disable, or revoke")
	}
	operation := args[0]
	config := flag.NewFlagSet("operator-auth "+operation, flag.ContinueOnError)
	state := config.String("state", "/auth-state", "private authentication state directory")
	anchor := config.String("anchor", "/auth-anchor", "independent recovery anchor directory")
	public := config.String("public", "/auth-public", "console socket directory")
	admin := config.String("admin", "/auth-admin", "administrative socket directory")
	consoleUID := config.Uint("console-uid", 65532, "authorized console UID")
	consoleGID := config.Uint("console-gid", 65530, "public socket group")
	authUID := config.Uint("authority-uid", 65531, "expected administrative socket peer UID")
	name := config.String("name", "", "operator username")
	if err := config.Parse(args[1:]); err != nil {
		return err
	}
	if config.NArg() != 0 || *consoleUID >= 1<<32 || *consoleGID >= 1<<32 || *authUID >= 1<<32 {
		return errors.New("invalid operator authentication command arguments")
	}
	db := filepath.Join(*state, "operators.db")
	trust := filepath.Join(*anchor, "generation")
	switch operation {
	case "init":
		return operatorauth.Init(db, trust)
	case "serve":
		authority, err := operatorauth.Open(db, trust)
		if err != nil {
			return err
		}
		defer authority.Close()
		ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer cancel()
		return operatorauth.Serve(ctx, authority, operatorauth.SocketConfig{
			PublicDir: *public, AdminDir: *admin, ConsoleUID: uint32(*consoleUID), ConsoleGID: uint32(*consoleGID),
		})
	case "create", "rotate", "disable", "revoke":
		req := operatorauth.Request{Operation: operation, Name: *name}
		if operation == "create" || operation == "rotate" {
			raw, err := io.ReadAll(io.LimitReader(os.Stdin, 514))
			if err != nil || len(raw) > 513 {
				return errors.New("invalid password input")
			}
			req.Password = strings.TrimSuffix(string(raw), "\n")
			clear(raw)
		}
		if status := operatorauth.Admin(context.Background(), *admin, uint32(*authUID), req); status != operatorauth.OK {
			return fmt.Errorf("operator administration failed (status %d)", status)
		}
		return nil
	default:
		return errors.New("unknown operator authentication command")
	}
}
