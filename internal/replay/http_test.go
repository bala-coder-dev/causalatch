package replay

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
)

const sampleRun = "0123456789abcdef0123456789abcdef"

func TestValidIDRequiresNonzeroLowercaseHex(t *testing.T) {
	for _, value := range []string{"0000000000000000", "ABCDEF0123456789", "000000000000000g", "000000000000000", "000000000000000é"} {
		if ValidID(value, 8) {
			t.Errorf("accepted invalid identity %q", value)
		}
	}
	if !ValidID("000000000000000a", 8) || !ValidID(sampleRun, 16) {
		t.Fatal("rejected valid identities")
	}
}

type runtimeFixture struct{ err error }

func (r runtimeFixture) RunIDs(context.Context, string, int) ([]string, error) {
	return []string{sampleRun}, r.err
}

func TestWeakAndListValidators(t *testing.T) {
	for _, tc := range []struct {
		values []string
		want   bool
	}{
		{[]string{` W/"current" `}, true},
		{[]string{`"first,with,commas", W/"current"`}, true},
		{[]string{`"first"`, `"current"`}, true},
		{[]string{`*`}, true},
		{[]string{`*`, `"unknown"`}, false},
		{[]string{`"current"junk`}, false},
		{[]string{`W/`}, false},
		{[]string{`"other"`}, false},
	} {
		if got := matchesValidator(tc.values, `"current"`); got != tc.want {
			t.Errorf("validator %v, got %v", tc.values, got)
		}
	}
}

type changingEvidence struct {
	runtime RuntimeEvidence
	spans   []Span
}

func (e *changingEvidence) RunIDs(context.Context, string, int) ([]string, error) {
	return nil, nil
}

func (e *changingEvidence) Incident(context.Context, string) (RuntimeEvidence, error) {
	copy := e.runtime
	copy.Records = slices.Clone(e.runtime.Records)
	return copy, nil
}

func (e *changingEvidence) ByRun(context.Context, string) ([]Span, error) {
	return slices.Clone(e.spans), nil
}

func (e *changingEvidence) ByTrace(ctx context.Context, id string) ([]Span, error) {
	return e.ByRun(ctx, id)
}

func TestSnapshotCacheObservesChangesInBothStores(t *testing.T) {
	reader := &changingEvidence{runtime: RuntimeEvidence{Records: []Record{{ID: "start", Kind: "operation.started", AtMS: 1}}}}
	handler := Engine{Runtime: reader, Telemetry: reader}.Handler()
	get := func(view, tag string) *httptest.ResponseRecorder {
		t.Helper()
		request := httptest.NewRequest(http.MethodGet, "/api/v1/incidents/"+sampleRun+view, nil)
		request.Header.Set("If-None-Match", tag)
		result := httptest.NewRecorder()
		handler.ServeHTTP(result, request)
		return result
	}
	missing := get("", "")
	first := missing.Header().Get("ETag")
	if unchanged := get("", "W/"+first); unchanged.Code != 304 || unchanged.Body.Len() != 0 {
		t.Fatal("identical snapshot not recognized")
	}
	reader.spans = []Span{{Ref: Ref{sampleRun, "0000000000000001"}, StartNS: 2, EndNS: 3}}
	late := get("", first)
	if late.Code != 200 || late.Header().Get("ETag") == first || !strings.Contains(late.Body.String(), `"telemetryEvidence":"present"`) {
		t.Fatal("delayed telemetry hidden by a validator", late.Code)
	}
	reader.runtime.Records = append(reader.runtime.Records, Record{ID: "terminal", Parent: "start", Kind: "incident.failed", AtMS: 2})
	changed := get("", late.Header().Get("ETag"))
	if changed.Code != 200 || !strings.Contains(changed.Body.String(), `"outcome":"incident.failed"`) {
		t.Fatal("new terminal evidence hidden by a validator", changed.Code)
	}
	reader.spans[0].EndNS++
	view := get("/timeline", "")
	if view.Code != 200 || !strings.Contains(view.Body.String(), `"endNs":"4"`) {
		t.Fatal("same-count replacement hidden from a named view", view.Code)
	}
}

func TestLargeSnapshotCachesOnlyValidatorAndFreshlyMatchedEvidence(t *testing.T) {
	reader := &changingEvidence{spans: make([]Span, MaxEvidence)}
	for i := range reader.spans {
		reader.spans[i] = Span{Ref: Ref{sampleRun, fmt.Sprintf("%016x", i+1)}, StartNS: uint64(i + 1), EndNS: uint64(i + 2)}
		if i > 0 {
			reader.spans[i].ParentID = reader.spans[i-1].SpanID
			if i%8 == 0 {
				reader.spans[i].Links = []Ref{reader.spans[0].Ref}
			}
		}
	}
	engine := Engine{Runtime: reader, Telemetry: reader}
	cache := new(snapshotCache)
	get := func(tag string) *httptest.ResponseRecorder {
		request := httptest.NewRequest(http.MethodGet, "/api/v1/incidents/"+sampleRun, nil)
		request.SetPathValue("runID", sampleRun)
		request.Header.Set("If-None-Match", tag)
		result := httptest.NewRecorder()
		engine.detail(result, request, cache)
		return result
	}
	first := get("")
	tag := first.Header().Get("ETag")
	entry := cache.Load()
	if first.Code != 200 || first.Body.Len() <= maxCachedBody || entry == nil || entry.etag != tag || entry.body != nil || entry.view.Graph.Nodes != nil {
		t.Fatalf("expected validator-only entry for %d bytes, got status %d", first.Body.Len(), first.Code)
	}
	if hit := get("W/" + tag); hit.Code != 304 || hit.Body.Len() != 0 {
		t.Fatalf("unchanged snapshot returned %d with %d bytes", hit.Code, hit.Body.Len())
	}
	if full := get(""); full.Code != 200 || full.Body.Len() != first.Body.Len() || full.Header().Get("ETag") != tag {
		t.Fatal("validator-only entry was used to answer an unconditional request")
	}
	reader.spans[len(reader.spans)-1].EndNS++
	if changed := get(tag); changed.Code != 200 || changed.Header().Get("ETag") == tag {
		t.Fatal("same-count change hidden from a conditional request")
	}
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
