package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestOperatorAuthReplicaQualification(t *testing.T) {
	if os.Getenv("CAUSALATCH_OPERATOR_REPLICA_INTEGRATION") != "1" {
		t.Skip("requires two packaged console replicas")
	}
	const origin = "http://127.0.0.1:8090"
	password, second := os.Getenv("CAUSALATCH_CONSOLE_PASSWORD"), os.Getenv("CAUSALATCH_SECOND_OPERATOR_PASSWORD")
	if password == "" || second == "" {
		t.Fatal("operator fixtures unavailable")
	}
	client := &http.Client{Timeout: 5 * time.Second}
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	type result struct {
		status           int
		token, body, tag string
		took             time.Duration
		err              error
	}
	invoke := func(port int, method, path, name, secret, token, from, source, tag string) result {
		var body io.Reader
		if name != "" {
			raw, _ := json.Marshal(map[string]string{"username": name, "password": secret})
			body = bytes.NewReader(raw)
		}
		r, err := http.NewRequestWithContext(ctx, method, "http://127.0.0.1:"+strconv.Itoa(port)+path, body)
		if err != nil {
			return result{err: err}
		}
		// A common configured origin is preserved by the ingress in a shared deployment.
		r.Host = "127.0.0.1:8090"
		r.Header.Set("Origin", from)
		r.Header.Set("X-Forwarded-For", source)
		r.Header.Set("If-None-Match", tag)
		if token != "" {
			r.AddCookie(&http.Cookie{Name: "causalatch_session", Value: token})
		}
		started := time.Now()
		response, err := client.Do(r)
		if err != nil {
			return result{err: err}
		}
		defer response.Body.Close()
		raw, err := io.ReadAll(io.LimitReader(response.Body, 1<<20))
		got := result{status: response.StatusCode, body: string(raw), tag: response.Header.Get("ETag"), took: time.Since(started), err: err}
		for _, c := range response.Cookies() {
			if c.Name == "causalatch_session" {
				got.token = c.Value
			}
		}
		return got
	}
	assert := func(got result, want int) {
		t.Helper()
		if got.err != nil || got.status != want {
			t.Fatalf("operator status=%d, wanted %d, network error=%v", got.status, want, got.err)
		}
	}
	login := func(port int, name, secret, token string) result {
		return invoke(port, "POST", "/api/v1/session", name, secret, token, origin, "", "")
	}
	session := func(port int, token string) result {
		return invoke(port, "GET", "/api/v1/session", "", "", token, "", "", "")
	}
	for _, port := range []int{8090, 8091} {
		assert(invoke(port, "GET", "/api/v1/incidents", "", "", "", "", "", ""), 401)
	}
	alice := login(8090, "alice", password, strings.Repeat("a", 64))
	assert(alice, 204)
	if alice.token == strings.Repeat("a", 64) || alice.token == "" {
		t.Fatal("session fixation")
	}
	bob := login(8091, "bob", second, "")
	assert(bob, 204)
	assert(session(8091, alice.token), 204)
	assert(session(8090, bob.token), 204)
	if bob.token == alice.token {
		t.Fatal("operator sessions collided")
	}
	cross := invoke(8091, "DELETE", "/api/v1/session", "", "", bob.token, "https://wrong.example", "", "")
	assert(cross, 403)
	assert(session(8090, bob.token), 204)
	wrong := login(8090, "bob", "wrong fixture passphrase", "")
	unknown := login(8091, "nonexistent", "wrong fixture passphrase", "")
	assert(wrong, 401)
	assert(unknown, 401)
	if wrong.body != unknown.body {
		t.Fatal("account existence disclosed")
	}
	var failMu sync.Mutex
	var attempts []result
	var group sync.WaitGroup
	// Exercise the two verifier slots and the shared rolling budget below
	// the separately qualified eight-connection Unix socket limit.
	for wave := range 2 {
		for i := range 6 {
			group.Go(func() {
				r := invoke(8090+i%2, "POST", "/api/v1/session", "bob", "wrong fixture passphrase", "", origin, "198.51.100."+strconv.Itoa(wave*6+i+1), "")
				failMu.Lock()
				attempts = append(attempts, r)
				failMu.Unlock()
			})
		}
		group.Wait()
	}
	var admitted int
	for _, r := range attempts {
		if r.status == 401 && r.err == nil {
			admitted++
			continue
		}
		assert(r, 429)
	}
	if admitted > 4 || admitted == 0 {
		t.Fatal("concurrent verifier or account/source budget failed", admitted)
	}
	// Fill any remaining pair budget across both replicas without waiting behind the KDF.
	for admitted < 4 {
		assert(login(8090+admitted%2, "bob", "wrong fixture passphrase", ""), 401)
		admitted++
	}
	assert(login(8091, "bob", second, ""), 429)
	var checks []result
	for range 32 {
		group.Go(func() {
			r := session(8091, alice.token)
			failMu.Lock()
			checks = append(checks, r)
			failMu.Unlock()
		})
	}
	group.Wait()
	if len(checks) != 32 {
		t.Fatal("missed request timing")
	}
	var timings []time.Duration
	for _, r := range checks {
		assert(r, 204)
		timings = append(timings, r.took)
	}
	slices.Sort(timings)
	t.Logf("session request under shared authority p50=%s p95=%s p99=%s; login samples=%s,%s",
		timings[15], timings[30], timings[31], alice.took, bob.took)
	root := os.Getenv("CAUSALATCH_AUTH_ROOT")
	admin := exec.CommandContext(ctx, "sudo", filepath.Join(filepath.Dir(root), "operator-admin"), "operator-auth", "revoke", "-admin", filepath.Join(root, "admin"), "-name", "bob")
	if err := admin.Run(); err != nil {
		t.Fatal("admin revocation failed", err)
	}
	assert(session(8090, bob.token), 401)
	assert(session(8091, bob.token), 401)
	assert(session(8091, alice.token), 204)
	denied := exec.CommandContext(ctx, "docker", "exec", "causalatch-durable-console-replica-1", "/causalatch", "operator-auth", "disable", "-name", "alice")
	if denied.Run() == nil {
		t.Fatal("replica accessed administrative socket")
	}
	outsider := exec.CommandContext(ctx, "sudo", "python3", "-c", `
import socket, sys
with socket.socket(socket.AF_UNIX) as conn:
    conn.settimeout(2)
    conn.connect(sys.argv[1])
    try:
        if conn.recv(1) != b'':
            raise SystemExit('unexpected RPC data')
    except ConnectionResetError:
        pass
`, os.Getenv("CAUSALATCH_AUTH_ROOT")+"/public/query.sock")
	if err := outsider.Run(); err != nil {
		t.Fatal("could not establish kernel rejection of unauthorized UID", err)
	}
	capacity := exec.CommandContext(ctx, "sudo", "python3", "-c", `
import contextlib, os, socket, sys
os.setgroups([65530])
os.setgid(int(sys.argv[2]))
os.setuid(int(sys.argv[1]))
with contextlib.ExitStack() as stack:
    for _ in range(8):
        peer = stack.enter_context(socket.socket(socket.AF_UNIX))
        peer.settimeout(0.5)
        peer.connect(sys.argv[3])
    with socket.socket(socket.AF_UNIX) as excess:
        excess.settimeout(0.5)
        excess.connect(sys.argv[3])
        try:
            if excess.recv(1) != b'':
                raise SystemExit('extra login socket returned data')
        except ConnectionResetError:
            pass
    # The older sockets must still be open. A listener failure is not a
    # passing overload result.
    peer.settimeout(0.05)
    try:
        peer.recv(1)
    except TimeoutError:
        pass
    else:
        raise SystemExit('admitted login socket closed early')
`, os.Getenv("CAUSALATCH_CONSOLE_UID"), os.Getenv("CAUSALATCH_CONSOLE_GID"), filepath.Join(root, "public", "login.sock"))
	if out, err := capacity.CombinedOutput(); err != nil {
		t.Fatalf("login transport capacity probe: %v\n%s", err, out)
	}
	assert(session(8091, alice.token), 204)
	t.Log("the login socket rejected its ninth connection while an admitted connection and session remained usable")
	for _, service := range []string{"auth", "console", "console-replica"} {
		out, err := exec.CommandContext(ctx, "docker", "logs", "causalatch-durable-"+service+"-1").CombinedOutput()
		if err != nil {
			t.Fatal("could not inspect service logs", service)
		}
		for _, secret := range []string{password, second, alice.token, bob.token} {
			if bytes.Contains(out, []byte(secret)) {
				t.Fatal("operator credential or token exposed in service log", service)
			}
		}
	}
	if err := exec.CommandContext(ctx, "docker", "restart", "causalatch-durable-auth-1").Run(); err != nil {
		t.Fatal("authority restart failed", err)
	}
	deadline := time.Now().Add(12 * time.Second)
	for {
		got := login(8091, "bob", second, "")
		if got.status == 429 && got.err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("no conservative hold after restarting authority", got.status)
		}
		time.Sleep(100 * time.Millisecond)
	}
	assert(session(8091, alice.token), 401)
	response := invoke(8091, "GET", "/api/v1/incidents", "", "", alice.token, "", "", "\"old-validated-tag\"")
	assert(response, 401)
	if response.tag != "" {
		t.Fatal("denied request evaluated evidence validator")
	}
	t.Log("two packaged replicas shared budgets, sessions and revocation; authority restart returned to its conservative hold")
}
