package console

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
	"testing/fstest"
)

type testSessions struct {
	token      string
	revoked    bool
	lastSource string
}

func (s *testSessions) Login(_ context.Context, name, password, source, old string) (int, string) {
	s.lastSource = source
	if name != "alice" || password != "a local integration password" {
		return 401, ""
	}
	s.token = strings.Repeat("d", 64)
	s.revoked = false
	return 204, s.token
}
func (s *testSessions) Check(_ context.Context, token string) int {
	if token == s.token && !s.revoked {
		return 204
	}
	return 401
}
func (s *testSessions) Logout(_ context.Context, token string) int {
	if token == s.token {
		s.revoked = true
	}
	return 204
}
func TestConsoleSessionBoundary(t *testing.T) {
	const origin = "https://console.example"
	sessions := &testSessions{}
	api := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(204) })
	assets := fstest.MapFS{"index.html": {Data: []byte("<title>Console</title>")}}
	handler, err := Handler(api, assets, origin, "", sessions)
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
	if r := call("POST", "/api/v1/session", "https://attacker.example", `{"username":"alice","password":"a local integration password"}`, nil); r.Code != 403 {
		t.Fatal(r.Code)
	}
	if r := call("POST", "/api/v1/session", origin, `{"password":"wrong","extra":"private"}`, nil); r.Code != 400 || strings.Contains(r.Body.String(), "private") {
		t.Fatal(r.Code)
	}
	created := call("POST", "/api/v1/session", origin, `{"username":"alice","password":"a local integration password"}`, nil)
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
	if _, err := Handler(api, assets, "http://shared.example", "", sessions); err == nil {
		t.Fatal("insecure shared origin accepted")
	}
}

func TestProxySourceBoundary(t *testing.T) {
	request := httptest.NewRequest("POST", "https://console.example/api/v1/session", nil)
	request.RemoteAddr = "192.0.2.9:9000"
	request.Header.Set("X-Forwarded-For", "198.51.100.7")
	a := auth{proxy: netip.MustParseAddr("192.0.2.8")}
	if ip, ok := a.source(request); !ok || ip != "192.0.2.9" {
		t.Fatal("trusted user supplied source", ip)
	}
	a.proxy = netip.MustParseAddr("192.0.2.9")
	if ip, ok := a.source(request); !ok || ip != "198.51.100.7" {
		t.Fatal("proxy source missing", ip)
	}
	request.Header.Add("X-Forwarded-For", "198.51.100.8")
	if _, ok := a.source(request); ok {
		t.Fatal("accepted ambiguous proxy source")
	}
}
