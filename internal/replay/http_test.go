package replay

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

const sampleRun = "0123456789abcdef0123456789abcdef"

type runtimeFixture struct{ err error }

func (r runtimeFixture) RunIDs(context.Context, string, int) ([]string, error) {
	return []string{sampleRun}, r.err
}
func (r runtimeFixture) Incident(context.Context, string) (RuntimeEvidence, error) {
	return RuntimeEvidence{Records: []Record{{ID: "incident", Kind: "operation.started", Operation: "private prompt", Resource: "private customer", AtMS: 1}}}, r.err
}

func TestInvestigationAPI(t *testing.T) {
	for _, tc := range []struct {
		path   string
		status int
		reader runtimeFixture
	}{
		{"/api/v1/incidents", 200, runtimeFixture{}},
		{"/api/v1/incidents?limit=101", 400, runtimeFixture{}},
		{"/api/v1/incidents?after=bad", 400, runtimeFixture{}},
		{"/api/v1/incidents/bad", 400, runtimeFixture{}},
		{"/api/v1/incidents/" + sampleRun, 200, runtimeFixture{}},
		{"/api/v1/incidents/" + sampleRun + "/graph", 200, runtimeFixture{}},
		{"/api/v1/incidents/" + sampleRun + "/timeline", 200, runtimeFixture{}},
		{"/api/v1/incidents/" + sampleRun + "/evidence", 200, runtimeFixture{}},
		{"/api/v1/incidents/" + sampleRun + "/explanation", 200, runtimeFixture{}},
		{"/api/v1/incidents/" + sampleRun + "/unknown", 404, runtimeFixture{}},
		{"/api/v1/incidents/" + sampleRun, 404, runtimeFixture{ErrNotFound}},
		{"/api/v1/incidents/" + sampleRun, 422, runtimeFixture{ErrLimit}},
		{"/api/v1/incidents/" + sampleRun, 503, runtimeFixture{errors.New("private backend error")}},
	} {
		request := httptest.NewRequest(http.MethodGet, tc.path, nil)
		recorder := httptest.NewRecorder()
		Engine{Runtime: tc.reader}.Handler().ServeHTTP(recorder, request)
		if recorder.Code != tc.status || strings.Contains(recorder.Body.String(), "private") {
			t.Errorf("%s: status %d, response %s", tc.path, recorder.Code, recorder.Body.String())
		}
	}
}

func TestConditionalIncidentAndSummary(t *testing.T) {
	endpoint := "/api/v1/incidents/" + sampleRun
	handler := Engine{Runtime: runtimeFixture{}}.Handler()
	first := httptest.NewRecorder()
	handler.ServeHTTP(first, httptest.NewRequest(http.MethodGet, endpoint, nil))
	etag := first.Header().Get("ETag")
	if first.Code != 200 || etag == "" {
		t.Fatal("snapshot validator missing")
	}
	next := httptest.NewRequest(http.MethodGet, endpoint, nil)
	next.Header.Set("If-None-Match", etag)
	cached := httptest.NewRecorder()
	handler.ServeHTTP(cached, next)
	if cached.Code != 304 || cached.Body.Len() != 0 {
		t.Fatal("snapshot should be unchanged", cached.Code)
	}
	summary := httptest.NewRecorder()
	handler.ServeHTTP(summary, httptest.NewRequest(http.MethodGet, endpoint+"/summary", nil))
	if summary.Code != 200 || strings.Contains(summary.Body.String(), "graph") || !strings.Contains(summary.Body.String(), `"events":1`) {
		t.Fatal("expected a bounded summary response", summary.Code)
	}
}
