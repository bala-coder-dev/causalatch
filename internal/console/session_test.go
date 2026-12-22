package console

import (
	"crypto/sha256"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"
	"time"
)

func TestConsoleSessionBoundary(t *testing.T) {
	const origin = "https://console.example"
	const pass = "a local integration password"
	api := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(204) })
	assets := fstest.MapFS{"index.html": {Data: []byte("<title>Console</title>")}}
	handler, err := Handler(api, assets, origin, pass)
	if err != nil {
		t.Fatal(err)
	}
	call := func(method, path, from, body string, cookie *http.Cookie) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, origin+path, strings.NewReader(body))
		if from != "" {
			r.Header.Set("Origin", from)
		}
		if cookie != nil {
			r.AddCookie(cookie)
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		return w
	}
	if r := call("GET", "/api/v1/incidents", "", "", nil); r.Code != 401 {
		t.Fatal(r.Code)
	}
	if r := call("POST", "/api/v1/session", "https://attacker.example", `{"password":"a local integration password"}`, nil); r.Code != 403 {
		t.Fatal(r.Code)
	}
	if r := call("POST", "/api/v1/session", origin, `{"password":"wrong","extra":"private"}`, nil); r.Code != 400 || strings.Contains(r.Body.String(), "private") {
		t.Fatal(r.Code)
	}
	created := call("POST", "/api/v1/session", origin, `{"password":"a local integration password"}`, nil)
	cookies := created.Result().Cookies()
	if created.Code != 204 || len(cookies) != 1 {
		t.Fatal(created.Code)
	}
	cookie := cookies[0]
	if !cookie.Secure || !cookie.HttpOnly || cookie.SameSite != http.SameSiteStrictMode || cookie.Name != "__Host-causalatch_session" ||
		cookie.Domain != "" || cookie.Path != "/" {
		t.Fatal("unsafe session cookie")
	}
	if r := call("GET", "/api/v1/incidents", "", "", cookie); r.Code != 204 {
		t.Fatal(r.Code)
	}
	if r := call("GET", "/api/v1/incidents", "https://attacker.example", "", cookie); r.Code != 403 {
		t.Fatal(r.Code)
	}
	if r := call("DELETE", "/api/v1/session", origin, "", cookie); r.Code != 204 {
		t.Fatal(r.Code)
	}
	if r := call("GET", "/api/v1/incidents", "", "", cookie); r.Code != 401 {
		t.Fatal(r.Code)
	}
	for range 12 {
		if r := call("POST", "/api/v1/session", origin, `{"password":"wrong"}`, nil); r.Code != 401 {
			t.Fatal(r.Code)
		}
	}
	if r := call("POST", "/api/v1/session", origin, `{"password":"wrong"}`, nil); r.Code != 429 {
		t.Fatal(r.Code)
	}
	if _, err := Handler(api, assets, "http://shared.example", pass); err == nil {
		t.Fatal("insecure shared origin accepted")
	}
}

func TestSessionExpiry(t *testing.T) {
	now := time.Now()
	value := strings.Repeat("a", 64)
	a := auth{cookie: "session", now: func() time.Time { return now }, sessions: map[[32]byte]time.Time{
		sha256.Sum256([]byte(value)): now.Add(lifetime),
	}}
	req := httptest.NewRequest("GET", "https://console.example/api/v1/incidents", nil)
	req.AddCookie(&http.Cookie{Name: a.cookie, Value: value})
	if !a.valid(req) {
		t.Fatal("new session rejected")
	}
	now = now.Add(lifetime)
	if a.valid(req) {
		t.Fatal("expired session accepted")
	}
}
