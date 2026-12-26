// Package console protects the local investigation UI with same-origin sessions.
package console

import (
	"bytes"
	"context"

	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"unicode/utf8"
)

const lifetimeSeconds = 8 * 60 * 60

type Sessions interface {
	Login(context.Context, string, string, string, string) (int, string)
	Check(context.Context, string) int
	Logout(context.Context, string) int
}

type auth struct {
	origin, host, cookie string
	secure               bool
	sessions             Sessions
	proxy                netip.Addr
}

func Handler(api http.Handler, assets fs.FS, origin, proxyIP string, sessions Sessions) (http.Handler, error) {
	if sessions == nil {
		return nil, errors.New("operator authentication is required")
	}
	var proxy netip.Addr
	if proxyIP != "" {
		var err error
		proxy, err = netip.ParseAddr(proxyIP)
		if err != nil || proxy.Zone() != "" {
			return nil, errors.New("invalid trusted console proxy")
		}
		proxy = proxy.Unmap()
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
	a := &auth{origin: origin, host: u.Host, cookie: cookie, secure: secure, sessions: sessions, proxy: proxy}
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
			if status := a.check(r); status != http.StatusNoContent {
				respond(w, status)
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

func (a *auth) token(r *http.Request) string {
	c, err := r.Cookie(a.cookie)
	if err != nil || len(c.Value) != 64 {
		return ""
	}
	return c.Value
}

func (a *auth) check(r *http.Request) int {
	token := a.token(r)
	if token == "" {
		return http.StatusUnauthorized
	}
	return a.sessions.Check(r.Context(), token)
}

func (a *auth) source(r *http.Request) (string, bool) {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return "", false
	}
	peer, err := netip.ParseAddr(host)
	if err != nil {
		return "", false
	}
	if a.proxy.IsValid() && peer.Unmap() == a.proxy {
		values := r.Header.Values("X-Forwarded-For")
		if len(values) != 1 {
			return "", false
		}
		source, err := netip.ParseAddr(strings.TrimSpace(values[0]))
		if err != nil || source.Zone() != "" {
			return "", false
		}
		return source.Unmap().String(), true
	}
	return peer.Unmap().String(), true
}

func (a *auth) session(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet {
		status := a.check(r)
		if status != http.StatusNoContent {
			respond(w, status)
			return
		}
		w.WriteHeader(status)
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
	old := a.token(r)
	if r.Method == http.MethodDelete {
		if old != "" {
			if status := a.sessions.Logout(r.Context(), old); status != http.StatusNoContent {
				respond(w, status)
				return
			}
		}
		a.setCookie(w, "", -1)
		w.WriteHeader(http.StatusNoContent)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 2048)
	body, err := io.ReadAll(r.Body)
	if err != nil || !utf8.Valid(body) {
		respond(w, http.StatusBadRequest)
		return
	}
	defer clear(body)
	var form struct {
		Username string
		Password string
	}
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&form); err != nil || !errors.Is(decoder.Decode(new(any)), io.EOF) {
		respond(w, 400)
		return
	}
	source, ok := a.source(r)
	if !ok {
		respond(w, 400)
		return
	}
	status, token := a.sessions.Login(r.Context(), form.Username, form.Password, source, old)
	if status != http.StatusNoContent {
		if status == http.StatusTooManyRequests {
			w.Header().Set("Retry-After", "60")
		}
		respond(w, status)
		return
	}
	a.setCookie(w, token, lifetimeSeconds)
	w.WriteHeader(http.StatusNoContent)
}
func (a *auth) setCookie(w http.ResponseWriter, value string, maxAge int) {
	http.SetCookie(w, &http.Cookie{Name: a.cookie, Value: value, Path: "/", HttpOnly: true, Secure: a.secure, SameSite: http.SameSiteStrictMode, MaxAge: maxAge})
}

func respond(w http.ResponseWriter, status int) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": http.StatusText(status)})
}
