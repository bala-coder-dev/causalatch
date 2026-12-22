package replay

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"sync/atomic"
)

const maxCachedBody = 8 << 20

type snapshotCache = atomic.Pointer[cachedSnapshot]

type cachedSnapshot struct {
	id       string
	evidence evidenceSnapshot
	view     Investigation
	body     []byte
	etag     string
}

func (c *cachedSnapshot) matches(id string, evidence evidenceSnapshot) bool {
	return c != nil && c.id == id && reflect.DeepEqual(c.evidence, evidence)
}

func encodeSnapshot(id string, evidence evidenceSnapshot, view Investigation) (*cachedSnapshot, error) {
	body, err := json.Marshal(view)
	if err != nil {
		return nil, err
	}
	return &cachedSnapshot{id: id, evidence: evidence, view: view, body: body, etag: fmt.Sprintf("\"%x\"", sha256.Sum256(body))}, nil
}

func (c *cachedSnapshot) forCache() *cachedSnapshot {
	if len(c.body) <= maxCachedBody {
		return c
	}
	// Keep only the bounded source evidence and validator for a large snapshot.
	return &cachedSnapshot{id: c.id, evidence: c.evidence, etag: c.etag}
}

func (c *cachedSnapshot) reply(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("ETag", c.etag)
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if matchesValidator(r.Header.Values("If-None-Match"), c.etag) {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(c.body)
}

func matchesValidator(values []string, etag string) bool {
	if len(values) == 1 && strings.TrimSpace(values[0]) == "*" {
		return true
	}
	matched := false
	for _, value := range values {
		for {
			value = strings.TrimLeft(value, " \t,")
			if value == "" {
				break
			}
			value = strings.TrimPrefix(value, "W/")
			if value == "" || value[0] != '"' {
				return false
			}
			end := strings.IndexByte(value[1:], '"')
			if end < 0 {
				return false
			}
			matched = matched || value[:end+2] == etag
			value = strings.TrimLeft(value[end+2:], " \t")
			if value != "" && value[0] != ',' {
				return false
			}
		}
	}
	return matched
}
