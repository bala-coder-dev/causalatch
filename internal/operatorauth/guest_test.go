package operatorauth

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestOperatorAuthGuestPowerLoss(t *testing.T) {
	stage := os.Getenv("CAUSALATCH_GUEST_STAGE")
	if !strings.HasPrefix(stage, "auth-") {
		t.Skip("requires the isolated power-cut guest")
	}
	db, anchorPath := "/disk/auth/operators.db", "/disk/anchor/generation"
	if point, ok := strings.CutPrefix(stage, "auth-cut-"); ok {
		for _, path := range []string{filepath.Dir(db), filepath.Dir(anchorPath)} {
			if err := os.Mkdir(path, 0700); err != nil {
				t.Fatal(err)
			}
		}
		if err := Init(db, anchorPath); err != nil {
			t.Fatal(err)
		}
		a, err := Open(db, anchorPath)
		if err != nil {
			t.Fatal(err)
		}
		if a.Change(0, "create", "alice", "guest only secure passphrase") != OK {
			t.Fatal("create")
		}
		a.elapsed = func(time.Time) time.Duration { return window }
		for range 6 {
			if status, _ := a.Login("alice", "a wrong passphrase", "192.0.2.7", ""); status != Invalid {
				t.Fatal(status)
			}
		}
		written := 0
		a.anchorHook = func(boundary string) error {
			if boundary == "written" {
				written++
			}
			if (written == 1 && boundary == point) || (written == 2 && point == "database-committed" && boundary == "written") {
				fmt.Println("CAUSALATCH_GUEST_CUT_" + stage)
				for {
					time.Sleep(time.Hour)
				}
			}
			return nil
		}
		a.Change(0, "disable", "alice", "")
		t.Fatal("did not reach power cut boundary")
	}
	point, ok := strings.CutPrefix(stage, "auth-recover-")
	if !ok {
		t.Fatal("unknown guest recovery stage")
	}
	a, err := Open(db, anchorPath)
	switch point {
	case "directory-synced":
		if err == nil {
			t.Fatal("pending generation accepted prior roster")
		}
	case "renamed":
		// A rename before directory sync can recover as either complete anchor.
		if err != nil {
			break
		}
		fallthrough
	case "synced", "database-committed":
		if err != nil {
			t.Fatal(err)
		}
		defer a.Close()
		if a.highAtStart != window {
			t.Fatal("acknowledged throttle timestamp lost")
		}
		if status, _ := a.Login("alice", "guest only secure passphrase", "192.0.2.7", ""); status != Limited {
			t.Fatal("reboot credited wall time", status)
		}
		a.elapsed = func(time.Time) time.Duration { return window - time.Nanosecond }
		if status, _ := a.Login("alice", "guest only secure passphrase", "192.0.2.7", ""); status != Limited {
			t.Fatal("released budget early", status)
		}
		a.elapsed = func(time.Time) time.Duration { return window }
		expected := OK
		if point == "database-committed" {
			expected = Invalid
		}
		if status, _ := a.Login("alice", "guest only secure passphrase", "192.0.2.7", ""); status != expected {
			t.Fatal("incorrect recovery", status, expected)
		}
	default:
		t.Fatal("unknown cut boundary")
	}
	fmt.Println("CAUSALATCH_GUEST_OK_" + stage)
}
