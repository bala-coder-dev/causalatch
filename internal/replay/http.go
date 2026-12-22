package replay

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"time"
)

func (e Engine) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/incidents", e.list)
	mux.HandleFunc("GET /api/v1/incidents/{runID}", e.detail)
	mux.HandleFunc("GET /api/v1/incidents/{runID}/{view}", e.detail)
	active := make(chan struct{}, 4)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case active <- struct{}{}:
			defer func() { <-active }()
			mux.ServeHTTP(w, r)
		default:
			failed(w, ErrUnavailable)
		}
	})
}

func (e Engine) list(w http.ResponseWriter, request *http.Request) {
	after := request.URL.Query().Get("after")
	limit := 25
	if raw := request.URL.Query().Get("limit"); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil || parsed < 1 || parsed > 100 {
			reply(w, 400, map[string]string{"error": "invalid limit"})
			return
		}
		limit = parsed
	}
	if after != "" && !ValidID(after, 16) {
		reply(w, 400, map[string]string{"error": "invalid cursor"})
		return
	}
	ctx, cancel := context.WithTimeout(request.Context(), 5*time.Second)
	defer cancel()
	ids, err := e.Runtime.RunIDs(ctx, after, limit)
	if err != nil {
		failed(w, err)
		return
	}
	var next string
	if len(ids) == limit {
		next = ids[len(ids)-1]
	}
	var total *int
	var atLeast bool
	if counter, ok := e.Runtime.(interface {
		CountRuns(context.Context) (int, bool, error)
	}); ok {
		if count, capped, err := counter.CountRuns(ctx); err == nil {
			total = &count
			atLeast = capped
		}
	}
	reply(w, 200, struct {
		Runs         []string `json:"runIds"`
		Next         string   `json:"next,omitempty"`
		Total        *int     `json:"total,omitempty"`
		TotalAtLeast bool     `json:"totalAtLeast,omitempty"`
	}{ids, next, total, atLeast})
}

func (e Engine) detail(w http.ResponseWriter, request *http.Request) {
	id, view := request.PathValue("runID"), request.PathValue("view")
	if !ValidID(id, 16) {
		reply(w, 400, map[string]string{"error": "invalid run ID"})
		return
	}
	switch view {
	case "", "summary", "graph", "timeline", "evidence", "explanation":
	default:
		failed(w, ErrNotFound)
		return
	}
	ctx, cancel := context.WithTimeout(request.Context(), 8*time.Second)
	defer cancel()
	result, err := e.Replay(ctx, id)
	if err != nil {
		failed(w, err)
		return
	}
	switch view {
	case "summary":
		reply(w, 200, summarize(result))
	case "graph":
		reply(w, 200, result.Graph)
	case "timeline":
		reply(w, 200, struct {
			Entries []Node  `json:"entries"`
			Issues  []Issue `json:"issues"`
		}{result.Graph.Nodes, result.Graph.Issues})
	case "evidence":
		reply(w, 200, struct {
			TicketVersion *int       `json:"ticketVersion,omitempty"`
			Mutations     []Mutation `json:"mutations"`
			Issues        []Issue    `json:"issues"`
		}{result.TicketVersion, result.Explanation.Mutations, result.Explanation.Issues})
	case "explanation":
		reply(w, 200, result.Explanation)
	default:
		snapshotReply(w, request, result)
	}
}

func snapshotReply(w http.ResponseWriter, r *http.Request, v Investigation) {
	body, err := json.Marshal(v)
	if err != nil {
		failed(w, err)
		return
	}
	etag := fmt.Sprintf("\"%x\"", sha256.Sum256(body))
	w.Header().Set("ETag", etag)
	w.Header().Set("Cache-Control", "no-store")
	if r.Header.Get("If-None-Match") == etag {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	_, _ = w.Write(body)
}

func failed(w http.ResponseWriter, err error) {
	code, message := 503, "evidence unavailable"
	switch {
	case errors.Is(err, ErrNotFound):
		code, message = 404, "incident not found"
	case errors.Is(err, ErrLimit):
		code, message = 422, "incident exceeds evidence limit"
	}
	reply(w, code, map[string]string{"error": message})
}

func reply(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}
