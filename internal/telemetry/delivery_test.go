package telemetry

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	bolt "go.etcd.io/bbolt"
	"google.golang.org/protobuf/proto"
)

type spoolCommitBarrier struct {
	bolt.DefaultLogger
	pause func()
}

func (b spoolCommitBarrier) Debugf(format string, _ ...any) {
	if format == "Committing transaction %d" {
		b.pause()
	}
}

type destinationTestTransport func(*http.Request) (*http.Response, error)

func (f destinationTestTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func TestDurableAdmissionSerializedWithDestinationMismatch(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, path := testSpool(t, durableLimits)
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
		committing, release := make(chan struct{}), make(chan struct{})
		resume := sync.OnceFunc(func() { close(release) })
		defer resume()
		barrier := spoolCommitBarrier{
			DefaultLogger: bolt.DefaultLogger{Logger: log.New(io.Discard, "", 0)},
			pause: sync.OnceFunc(func() {
				close(committing)
				<-release
			}),
		}
		db, err := bolt.Open(path, 0600, &bolt.Options{Logger: &barrier})
		if err != nil {
			t.Fatal(err)
		}
		s.db = db
		admitted := make(chan error, 1)
		go func() { admitted <- s.admit(t.Context(), []Span{spoolTestRow(1)}) }()
		// The admission callback has returned, but bbolt has yet to write.
		<-committing

		verified := make(chan error, 1)
		dest := ClickHouse{URL: "http://warehouse", Client: &http.Client{
			Transport: destinationTestTransport(func(*http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader("e0239fcf-51eb-4bf4-8f5f-4361171881ef\n"))}, nil
			}),
		}}
		go func() {
			verified <- s.verifyDestination(t.Context(), dest, dest.URL+"\ne0239fcf-51eb-4bf4-8f5f-4361171881ee")
		}()
		synctest.Wait()
		if s.mismatch.Load() {
			t.Fatal("mismatch became active before the in-flight admission committed")
		}
		resume()
		if err := <-admitted; err != nil {
			t.Fatal("admission ordered before mismatch failed", err)
		}
		if err := <-verified; !errors.Is(err, errDestinationMismatch) {
			t.Fatal("replacement UUID did not activate the admission block", err)
		}
		if err := s.admit(t.Context(), []Span{spoolTestRow(2)}); !errors.Is(err, errDestinationMismatch) {
			t.Fatal("admission ordered after mismatch was allowed", err)
		}
		if got := observedCounts(t, s); got.identities != 1 {
			t.Fatal("unexpected admitted identities", got)
		}
	})
}

func TestDurableAdmissionRemainsBlockedOnMismatchPersistenceFailure(t *testing.T) {
	s, path := testSpool(t, durableLimits)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	readOnly, err := bolt.Open(path, 0600, &bolt.Options{ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	s.db = readOnly
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := s.markDestination(ctx, true); !errors.Is(err, bolt.ErrDatabaseReadOnly) {
		t.Fatal("expected marker persistence failure", err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	writable, err := bolt.Open(path, 0600, nil)
	if err != nil {
		t.Fatal(err)
	}
	s.db = writable
	if err := s.admit(t.Context(), []Span{spoolTestRow(1)}); !errors.Is(err, errDestinationMismatch) {
		t.Fatal("admission resumed after the marker write failed", err)
	}
	if err := s.markDestination(t.Context(), false); err != nil {
		t.Fatal(err)
	}
	if err := s.admit(t.Context(), []Span{spoolTestRow(1)}); err != nil {
		t.Fatal("a positive match did not restore admission after storage recovered", err)
	}
}

func TestDurableDestinationMismatchSurvivesOutage(t *testing.T) {
	const original = "e0239fcf-51eb-4bf4-8f5f-4361171881ee"
	const replacement = "e0239fcf-51eb-4bf4-8f5f-4361171881ef"
	var scenario atomic.Int32
	var inserts atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch query := r.URL.Query().Get("query"); {
		case strings.HasPrefix(query, "INSERT"):
			inserts.Add(1)
		case strings.HasPrefix(query, "SELECT count()"):
			_, _ = io.WriteString(w, "0\n")
		default:
			switch scenario.Load() {
			case 0:
				_, _ = io.WriteString(w, original+"\n")
			case 1:
				w.WriteHeader(503)
			case 2:
				_, _ = io.WriteString(w, replacement+"\n")
			case 3:
				// A successful empty metadata result proves the bound table is absent
				// or no longer meets its required layout.
			case 4:
				w.WriteHeader(401)
			}
		}
	}))
	defer server.Close()
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "telemetry.db")
	open := func() *Spool {
		t.Helper()
		s, err := OpenSpool(path)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = s.Close() })
		return s
	}
	dest := ClickHouse{URL: server.URL, Client: server.Client()}
	s := open()
	if err := s.PrepareDelivery(t.Context(), dest); err != nil {
		t.Fatal(err)
	}
	if err := s.admit(t.Context(), []Span{spoolTestRow(1)}); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	scenario.Store(1)
	s = open()
	if err := s.PrepareDelivery(t.Context(), dest); !errors.Is(err, errDestinationUnavailable) {
		t.Fatal("offline restart accepted an unverified destination", err)
	}
	scenario.Store(2)
	batch, err := s.next()
	if err != nil || batch.key == nil {
		t.Fatal(err)
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	if err := s.deliverBatch(t.Context(), dest, batch, logger); !errors.Is(err, errDestinationMismatch) || inserts.Load() != 0 {
		t.Fatal("delivery to replacement destination was attempted", err)
	}
	if err := s.admit(t.Context(), []Span{spoolTestRow(2)}); !errors.Is(err, errDestinationMismatch) {
		t.Fatal("replacement destination did not block admission", err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s = open()
	if err := s.PrepareDelivery(t.Context(), dest); !errors.Is(err, errDestinationMismatch) {
		t.Fatal("startup accepted a different UUID at the same URL", err)
	}
	for _, state := range []int32{1, 3, 4} {
		scenario.Store(state)
		if err := s.PrepareDelivery(t.Context(), dest); err == nil {
			t.Fatal("startup cleared mismatch without validating the original", state)
		}
	}
	scenario.Store(0)
	if err := s.PrepareDelivery(t.Context(), dest); err != nil {
		t.Fatal(err)
	}
	if err := s.admit(t.Context(), []Span{spoolTestRow(2)}); err != nil {
		t.Fatal(err)
	}
	wrongEndpoint := dest
	wrongEndpoint.URL += "/other"
	if err := s.PrepareDelivery(t.Context(), wrongEndpoint); !errors.Is(err, errDestinationMismatch) {
		t.Fatal("startup accepted a different endpoint", err)
	}
	if err := s.admit(t.Context(), []Span{spoolTestRow(3)}); !errors.Is(err, errDestinationMismatch) {
		t.Fatal("different endpoint did not block admission", err)
	}
}

func TestDurableAdmissionCannotAcknowledgeWhileWriterBlocked(t *testing.T) {
	s, _ := testSpool(t, durableLimits)
	request, _ := pair(t)
	body, err := proto.Marshal(request)
	if err != nil {
		t.Fatal(err)
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	handler := NewDurableReceiver(s, logger)
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	s.writer <- struct{}{}
	r := httptest.NewRequest("POST", "/v1/traces", bytes.NewReader(body)).WithContext(ctx)
	r.Header.Set("Content-Type", "application/x-protobuf")
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, r)
	<-s.writer
	if w.Code != 503 || observedCounts(t, s).identities != 0 {
		t.Fatal("timed-out writer acknowledged evidence", w.Code)
	}
}

func TestDurableDeliveryUncertainAcknowledgement(t *testing.T) {
	const uuid = "e0239fcf-51eb-4bf4-8f5f-4361171881ee"
	var mu sync.Mutex
	var inserts [][]byte
	reject := false
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch q := r.URL.Query().Get("query"); {
		case bytes.HasPrefix([]byte(q), []byte("SELECT toString(uuid)")):
			_, _ = io.WriteString(w, uuid+"\n")
		case bytes.HasPrefix([]byte(q), []byte("SELECT count()")):
			_, _ = io.WriteString(w, "0\n")
		default:
			body, _ := io.ReadAll(r.Body)
			inserts = append(inserts, body)
			switch {
			case reject:
				w.Header().Set("X-ClickHouse-Exception-Code", "27")
				w.WriteHeader(400)
			case len(inserts) == 1:
				// A truncated response leaves the insert outcome uncertain.
				w.Header().Set("Content-Length", "12")
				w.WriteHeader(200)
				_, _ = io.WriteString(w, "partial")
			default:
				w.Header().Set("X-ClickHouse-Summary", `{"written_rows":"1"}`)
			}
		}
	}))
	defer server.Close()
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	s, err := OpenSpool(filepath.Join(dir, "telemetry.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	dest := ClickHouse{URL: server.URL, Client: server.Client()}
	if err := s.PrepareDelivery(t.Context(), dest); err != nil {
		t.Fatal(err)
	}
	row := Span{TraceID: "trace", SpanID: "one", End: 1}
	if err := s.admit(t.Context(), []Span{row}); err != nil {
		t.Fatal(err)
	}
	batch, err := s.next()
	if err != nil {
		t.Fatal(err)
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	if err := s.deliverBatch(t.Context(), dest, batch, logger); err == nil || observedCounts(t, s).pendingSpans != 1 {
		t.Fatal("partial response was accepted")
	}
	if err := s.deliverBatch(t.Context(), dest, batch, logger); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	identical := len(inserts) == 2 && bytes.Equal(inserts[0], inserts[1])
	reject = true
	mu.Unlock()
	if got := observedCounts(t, s); got.identities != 1 || got.pendingSpans != 0 || !identical {
		t.Fatal("retry changed evidence", got)
	}
	row.SpanID = "two"
	if err := s.admit(t.Context(), []Span{row}); err != nil {
		t.Fatal(err)
	}
	batch, err = s.next()
	if err != nil {
		t.Fatal(err)
	}
	if err := s.deliverBatch(t.Context(), dest, batch, logger); err != nil {
		t.Fatal(err)
	}
	if err := s.db.View(func(tx *bolt.Tx) error {
		if tx.Bucket(spoolPending).Get(batch.key) != nil || !bytes.Equal(tx.Bucket(spoolQuarantine).Get(batch.key), batch.record) {
			t.Fatal("definitive error did not preserve evidence in quarantine")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if got := observedCounts(t, s); got.identities != 2 || got.pendingSpans != 1 {
		t.Fatal(got)
	}
}

func TestDurableProcessCrash(t *testing.T) {
	if path := os.Getenv("CAUSALATCH_CRASH_SPOOL"); path != "" {
		s, err := OpenSpool(path)
		if err != nil {
			t.Fatal(err)
		}
		request, _ := pair(t)
		body, err := proto.Marshal(request)
		if err != nil {
			t.Fatal(err)
		}
		switch os.Getenv("CAUSALATCH_CRASH_STAGE") {
		case "before":
			tx, err := s.db.Begin(true)
			if err != nil {
				t.Fatal(err)
			}
			if err := tx.Bucket(spoolMeta).Put([]byte("uncommitted"), []byte("marker")); err != nil {
				t.Fatal(err)
			}
		case "after":
			r := httptest.NewRequest("POST", "/v1/traces", bytes.NewReader(body))
			r.Header.Set("Content-Type", "application/x-protobuf")
			w := httptest.NewRecorder()
			NewDurableReceiver(s, slog.New(slog.NewTextHandler(io.Discard, nil))).ServeHTTP(w, r)
			if w.Code != 200 {
				t.Fatal(w.Code)
			}
		}
		if err := os.WriteFile(path+".ready", nil, 0600); err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Minute)
		return
	}
	for _, stage := range []string{"before", "after"} {
		t.Run(stage, func(t *testing.T) {
			s, path := testSpool(t, durableLimits)
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command(os.Args[0], "-test.run=^TestDurableProcessCrash$")
			cmd.Env = append(os.Environ(), "CAUSALATCH_CRASH_SPOOL="+path, "CAUSALATCH_CRASH_STAGE="+stage)
			var output bytes.Buffer
			cmd.Stdout, cmd.Stderr = &output, &output
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if cmd.ProcessState == nil {
					_ = cmd.Process.Kill()
					_ = cmd.Wait()
				}
			})
			deadline := time.Now().Add(10 * time.Second)
			for {
				if _, err := os.Stat(path + ".ready"); err == nil {
					break
				}
				if time.Now().After(deadline) {
					_ = cmd.Process.Kill()
					_ = cmd.Wait()
					t.Fatalf("child never reached crash point: %s", &output)
				}
				time.Sleep(10 * time.Millisecond)
			}
			if err := cmd.Process.Kill(); err != nil {
				t.Fatal(err)
			}
			if err := cmd.Wait(); err == nil {
				t.Fatal("child exited without the forced termination")
			}
			reopened, err := OpenSpool(path)
			if err != nil {
				t.Fatal(err)
			}
			defer reopened.Close()
			want := uint64(0)
			if stage == "after" {
				want = 2
			}
			if got := observedCounts(t, reopened); got.identities != want || got.pendingSpans != want {
				t.Fatal(got)
			}
			if err := reopened.db.View(func(tx *bolt.Tx) error {
				if tx.Bucket(spoolMeta).Get([]byte("uncommitted")) != nil {
					t.Fatal("uncommitted state survived")
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		})
	}
}
