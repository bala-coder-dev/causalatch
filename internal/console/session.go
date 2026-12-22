// Package console protects the local investigation UI with same-origin sessions.
package console

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

const lifetime = 8 * time.Hour

type auth struct {
	origin, host, cookie string
	secure               bool
	password             [sha256.Size]byte
	mu                   sync.Mutex
	sessions             map[[sha256.Size]byte]time.Time
	failures             int
	window               time.Time
	now                  func() time.Time
}

func Handler(api http.Handler, assets fs.FS, origin, password string) (http.Handler, error) {
	if len(password) < 16 || len(password) > 512 {
		return nil, errors.New("console password must contain 16 to 512 bytes")
	}
	u, err := url.Parse(origin)
	if err != nil || u.Host == "" || u.User != nil || u.Path != "" || u.RawQuery != "" || u.Fragment != "" || (u.Scheme != "http" && u.Scheme != "https") {
		return nil, errors.New("console origin must be an exact HTTP or HTTPS origin")
	}
	secure := u.Scheme == "https"
	host := u.Hostname()
	ip := net.ParseIP(host)
	if !secure && host != "localhost" && (ip == nil || !ip.IsLoopback()) {
		return nil, errors.New("console requires HTTPS except at a loopback origin")
	}
	cookie := "causalatch_session"
	if secure {
		cookie = "__Host-causalatch_session"
	}
	a := &auth{origin: origin, host: u.Host, cookie: cookie, secure: secure, password: sha256.Sum256([]byte(password)), sessions: make(map[[sha256.Size]byte]time.Time), now: time.Now}
	index, err := fs.ReadFile(assets, "index.html")
	if err != nil {
		return nil, errors.New("console frontend build is unavailable")
	}
	files := http.FileServerFS(assets)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data:; font-src 'self'; connect-src 'self'; base-uri 'none'; frame-ancestors 'none'; form-action 'self'")
		if !strings.EqualFold(r.Host, a.host) || (r.Header.Get("Origin") != "" && r.Header.Get("Origin") != a.origin) {
			respond(w, 403)
			return
		}
		if r.URL.Path == "/api/v1/session" {
			a.session(w, r)
			return
		}
		if strings.HasPrefix(r.URL.Path, "/api/") {
			if !a.valid(r) {
				respond(w, 401)
				return
			}
			api.ServeHTTP(w, r)
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			respond(w, 405)
			return
		}
		if strings.HasPrefix(r.URL.Path, "/assets/") {
			files.ServeHTTP(w, r)
			return
		}
		if r.URL.Path != "/" && !strings.HasPrefix(r.URL.Path, "/incidents/") {
			respond(w, 404)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		if r.Method == http.MethodGet {
			_, _ = w.Write(index)
		}
	}), nil
}

func (a *auth) valid(r *http.Request) bool {
	c, err := r.Cookie(a.cookie)
	if err != nil || len(c.Value) != 64 {
		return false
	}
	key := sha256.Sum256([]byte(c.Value))
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.sessions[key].After(a.now())
}

func (a *auth) session(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet {
		if !a.valid(r) {
			respond(w, 401)
			return
		}
		w.WriteHeader(204)
		return
	}
	if r.Method != http.MethodPost && r.Method != http.MethodDelete {
		respond(w, 405)
		return
	}
	if r.Header.Get("Origin") != a.origin {
		respond(w, 403)
		return
	}
	if r.Method == http.MethodDelete {
		if old, err := r.Cookie(a.cookie); err == nil {
			a.mu.Lock()
			delete(a.sessions, sha256.Sum256([]byte(old.Value)))
			a.mu.Unlock()
		}
		a.setCookie(w, "", -1)
		w.WriteHeader(204)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 2048)
	var form struct {
		Password string `json:"password"`
	}
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&form); err != nil || !errors.Is(decoder.Decode(new(any)), io.EOF) {
		respond(w, 400)
		return
	}
	hash := sha256.Sum256([]byte(form.Password))
	a.mu.Lock()
	defer a.mu.Unlock()
	now := a.now()
	if !now.Before(a.window) {
		a.window = now.Add(time.Minute)
		a.failures = 0
	}
	if a.failures >= 12 {
		w.Header().Set("Retry-After", "60")
		respond(w, 429)
		return
	}
	if subtle.ConstantTimeCompare(hash[:], a.password[:]) != 1 {
		a.failures++
		respond(w, 401)
		return
	}
	for key, expires := range a.sessions {
		if !expires.After(now) {
			delete(a.sessions, key)
		}
	}
	if old, err := r.Cookie(a.cookie); err == nil {
		delete(a.sessions, sha256.Sum256([]byte(old.Value)))
	}
	if len(a.sessions) >= 256 {
		respond(w, 503)
		return
	}
	var token [32]byte
	if _, err := rand.Read(token[:]); err != nil {
		respond(w, 503)
		return
	}
	value := hex.EncodeToString(token[:])
	a.sessions[sha256.Sum256([]byte(value))] = now.Add(lifetime)
	a.setCookie(w, value, int(lifetime/time.Second))
	w.WriteHeader(204)
}

func (a *auth) setCookie(w http.ResponseWriter, value string, maxAge int) {
	http.SetCookie(w, &http.Cookie{Name: a.cookie, Value: value, Path: "/", HttpOnly: true, Secure: a.secure, SameSite: http.SameSiteStrictMode, MaxAge: maxAge})
}

func respond(w http.ResponseWriter, status int) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": http.StatusText(status)})
}
