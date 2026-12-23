package telemetry

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	bolt "go.etcd.io/bbolt"
)

const offlineOriginalUUID = "e0239fcf-51eb-4bf4-8f5f-4361171881ee"
const offlineReplacementUUID = "e0239fcf-51eb-4bf4-8f5f-4361171881ef"

func TestDurableAdmissionOfflineRestartAfterMarkerFailure(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
	defer cancel()
	var state atomic.Int32
	warehouse := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Query().Get("query"), "SELECT count()") {
			fmt.Fprintln(w, "0")
			return
		}
		switch state.Load() {
		case 0:
			fmt.Fprintln(w, offlineOriginalUUID)
		case 1:
			w.WriteHeader(http.StatusServiceUnavailable)
		case 2:
			fmt.Fprintln(w, offlineReplacementUUID)
		}
	}))
	defer warehouse.Close()
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "restart.db")
	child := func(mode string) *exec.Cmd {
		cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestDurableOfflineRestartChild$")
		cmd.Env = append(os.Environ(), "CAUSALATCH_OFFLINE_CHILD="+mode,
			"CAUSALATCH_OFFLINE_FILE="+path, "CAUSALATCH_OFFLINE_URL="+warehouse.URL)
		return cmd
	}
	out, err := child("lose-marker").CombinedOutput()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 42 || !strings.Contains(string(out), "marker write failed with admission blocked") {
		t.Fatalf("marker-failure process did not terminate at the expected point: %v\n%s", err, out)
	}
	state.Store(1)
	waitOffline := func() (*exec.Cmd, <-chan string) {
		t.Helper()
		cmd := child("restart")
		stdout, err := cmd.StdoutPipe()
		if err != nil {
			t.Fatal(err)
		}
		cmd.Stderr = cmd.Stdout
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if cmd.ProcessState == nil {
				_ = cmd.Process.Kill()
				_ = cmd.Wait()
			}
		})
		lines := make(chan string)
		go func() {
			defer close(lines)
			scanner := bufio.NewScanner(stdout)
			for scanner.Scan() {
				select {
				case lines <- scanner.Text():
				case <-ctx.Done():
					return
				}
			}
		}()
		select {
		case line := <-lines:
			if !strings.Contains(line, "waiting for durable telemetry destination verification") {
				t.Fatalf("first offline startup event was %q", line)
			}
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		return cmd, lines
	}
	restarted, lines := waitOffline()
	select {
	case line := <-lines:
		if !strings.Contains(line, "waiting for durable telemetry destination verification") {
			t.Fatalf("second offline startup event was %q", line)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if err := restarted.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = restarted.Wait()
	state.Store(2)
	if out, err := child("restart").CombinedOutput(); err == nil || !strings.Contains(string(out), errDestinationMismatch.Error()) ||
		strings.Contains(string(out), "startup admitted") {
		t.Fatalf("replacement warehouse startup: %v\n%s", err, out)
	}
	state.Store(1)
	restarted, lines = waitOffline()
	state.Store(0)
	var recovered bool
	for line := range lines {
		recovered = recovered || strings.Contains(line, "startup admitted after original UUID verification")
	}
	if err := restarted.Wait(); err != nil || !recovered {
		t.Fatalf("verification of the original warehouse did not restore admission: %v", err)
	}
}

func TestDurableOfflineRestartChild(t *testing.T) {
	mode := os.Getenv("CAUSALATCH_OFFLINE_CHILD")
	if mode == "" {
		t.Skip("subprocess helper")
	}
	path := os.Getenv("CAUSALATCH_OFFLINE_FILE")
	dest := ClickHouse{URL: os.Getenv("CAUSALATCH_OFFLINE_URL"), Client: &http.Client{Timeout: time.Second}}
	s, err := OpenSpool(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if mode == "lose-marker" {
		if err := s.PrepareDelivery(t.Context(), dest); err != nil {
			t.Fatal(err)
		}
		if err := s.admit(t.Context(), []Span{spoolTestRow(1)}); err != nil {
			t.Fatal(err)
		}
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
		s.db, err = bolt.Open(path, 0600, &bolt.Options{ReadOnly: true})
		if err != nil {
			t.Fatal(err)
		}
		dest.Client = &http.Client{Transport: destinationTestTransport(func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(offlineReplacementUUID))}, nil
		})}
		if err := s.PrepareDelivery(t.Context(), dest); !errors.Is(err, errDestinationMismatch) || !errors.Is(err, bolt.ErrDatabaseReadOnly) {
			t.Fatal("expected mismatch and marker write failure", err)
		}
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
		s.db, err = bolt.Open(path, 0600, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := s.db.View(func(tx *bolt.Tx) error {
			if tx.Bucket(spoolMeta).Get(spoolMismatchKey) != nil {
				return errors.New("fault fixture unexpectedly persisted the mismatch marker")
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if err := s.admit(t.Context(), []Span{spoolTestRow(2)}); !errors.Is(err, errDestinationMismatch) {
			t.Fatal("admission was not blocked before process termination", err)
		}
		fmt.Println("marker write failed with admission blocked")
		os.Exit(42)
	}
	logger := slog.New(slog.NewTextHandler(os.Stdout, nil))
	if err := s.WaitForDelivery(t.Context(), dest, logger); err != nil {
		t.Fatal(err)
	}
	if before := observedCounts(t, s); before.identities != 1 {
		t.Fatalf("more than one identity persisted before startup verification: %+v", before)
	}
	if err := s.admit(t.Context(), []Span{spoolTestRow(1), spoolTestRow(2)}); err != nil {
		t.Fatal(err)
	}
	if after := observedCounts(t, s); after.identities != 2 {
		t.Fatalf("retry duplicated or lost evidence: %+v", after)
	}
	fmt.Println("startup admitted after original UUID verification")
}
