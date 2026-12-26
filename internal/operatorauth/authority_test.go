package operatorauth

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

func TestThrottleHistoryBound(t *testing.T) {
	h := history{Attempts: []attempt{}}
	for slot := 0; slot < 5; slot++ {
		now := time.Duration(slot) * time.Minute
		for n := 0; n < 60; n++ {
			name := sha256.Sum256([]byte(fmt.Sprintf("%d/%d", slot, n)))
			if !h.reserve(now, name, name) {
				t.Fatal("admitted budget short", slot, n)
			}
		}
	}
	if len(h.Attempts) != 300 || !h.valid() {
		t.Fatal("invalid bound", len(h.Attempts))
	}
	for n := 0; n < 10000; n++ {
		id := sha256.Sum256([]byte(fmt.Sprint(n)))
		if h.reserve(5*time.Minute-time.Nanosecond, id, id) {
			t.Fatal("released a live reservation")
		}
	}
	if len(h.Attempts) != 300 {
		t.Fatal("rejected churn changed retained size")
	}
	id := sha256.Sum256([]byte("new source"))
	if !h.reserve(5*time.Minute, id, id) || len(h.Attempts) != 241 {
		t.Fatal("window failed to recover")
	}
}

func TestPasswordProfile(t *testing.T) {
	if passwordOK("too short") || !passwordOK("a long passphrase works") || passwordOK(string(make([]byte, 513))) || passwordOK(string([]byte{255})) {
		t.Fatal("password bounds")
	}
	v := newVerifier("a long passphrase works")
	if !v.valid() || !v.matches("a long passphrase works") {
		t.Fatal("valid verifier failed")
	}
	v.Profile = 255
	if v.valid() || v.matches("a long passphrase works") {
		t.Fatal("invalid profile accepted")
	}
}

func fixture(t *testing.T) (string, string) {
	t.Helper()
	if runtime.GOOS != "linux" {
		t.Skip("requires Linux durable files and directory sync")
	}
	privateDir := func() string {
		dir := filepath.Join(t.TempDir(), "private")
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
		return dir
	}
	db := filepath.Join(privateDir(), "auth.db")
	anchor := filepath.Join(privateDir(), "anchor")
	if err := Init(db, anchor); err != nil {
		t.Fatal(err)
	}
	return db, anchor
}

func TestSessionExpiryRotationAndVerificationProfile(t *testing.T) {
	path, anchorPath := fixture(t)
	a, err := Open(path, anchorPath)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	const password = "operator-only fixture passphrase"
	if a.Change(0, "create", "alice", password) != OK {
		t.Fatal("create")
	}
	elapsed := window
	a.elapsed = func(time.Time) time.Duration { return elapsed }
	first, old := a.Login("alice", password, "192.0.2.7", "")
	second, token := a.Login("alice", password, "192.0.2.7", old)
	if first != OK || second != OK || token == old || a.Check(old) != Invalid || a.Check(token) != OK {
		t.Fatal("session did not rotate")
	}
	elapsed += lifetime - time.Nanosecond
	if a.Check(token) != OK {
		t.Fatal("session expired before its absolute deadline")
	}
	elapsed++
	if a.Check(token) != Invalid {
		t.Fatal("session survived its deadline")
	}
}

func TestAnchorRejectsStaleRosterAndCorruption(t *testing.T) {
	path, anchorPath := fixture(t)
	a, err := Open(path, anchorPath)
	if err != nil {
		t.Fatal(err)
	}
	if a.Change(0, "create", "alice", "alice a unique passphrase") != OK {
		t.Fatal("create")
	}
	a.Close()
	old, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	a, err = Open(path, anchorPath)
	if err != nil {
		t.Fatal(err)
	}
	if a.Change(0, "disable", "alice", "") != OK {
		t.Fatal("disable")
	}
	a.Close()
	if err = os.WriteFile(path, old, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err = Open(path, anchorPath); !errors.Is(err, ErrState) {
		t.Fatal("accepted stale database", err)
	}
	if err = os.WriteFile(anchorPath, []byte("{broken"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err = Open(path, anchorPath); !errors.Is(err, ErrState) {
		t.Fatal("accepted corrupt anchor", err)
	}
}

func TestAnchorAtomicBoundaries(t *testing.T) {
	_, path := fixture(t)
	before, err := loadAnchor(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, stop := range []string{"written", "synced", "renamed"} {
		after := before
		after.Generation++
		after.Pending = true
		expected := before
		if stop == "renamed" {
			expected = after
		}
		err = saveAnchor(path, after, func(step string) error {
			if step == stop {
				return errors.New("injected interruption")
			}
			return nil
		})
		if err == nil {
			t.Fatal("missing fault")
		}
		got, err := loadAnchor(path)
		if err != nil || got != expected {
			t.Fatalf("phase %s has neither expected durable state: %v", stop, err)
		}
	}
}

func TestRestartConservativelyKeepsThrottleAndDropsSessions(t *testing.T) {
	path, anchorPath := fixture(t)
	a, err := Open(path, anchorPath)
	if err != nil {
		t.Fatal(err)
	}
	if a.Change(0, "create", "alice", "alice a unique passphrase") != OK {
		t.Fatal("create")
	}
	elapsed := 6 * time.Minute
	a.elapsed = func(time.Time) time.Duration { return elapsed }
	code, token := a.Login("alice", "alice a unique passphrase", "192.0.2.7", "")
	if code != OK || a.Check(token) != OK {
		t.Fatal("successful login", code)
	}
	for n := 0; n < 5; n++ {
		code, _ = a.Login("alice", "incorrect password value", "192.0.2.7", "")
		if code != Invalid {
			t.Fatal("expected a verification", code)
		}
	}
	a.Close()
	a, err = Open(path, anchorPath)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	elapsed = window - time.Nanosecond
	a.elapsed = func(time.Time) time.Duration { return elapsed }
	if a.highAtStart != 6*time.Minute || a.Check(token) != Invalid {
		t.Fatal("restart state incorrect")
	}
	if status, _ := a.Login("alice", "alice a unique passphrase", "192.0.2.7", ""); status != Limited {
		t.Fatal("early release", status)
	}
	elapsed = window
	if status, _ := a.Login("alice", "alice a unique passphrase", "192.0.2.7", ""); status != OK {
		t.Fatal("no recovery", status)
	}
}
