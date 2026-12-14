package nzbd

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/pjunod/monarr/internal/ports"
)

// priorityServer is the slice of Runner's native API the priority calls use:
// a job read and the priority write, over one in-memory queue.
type priorityServer struct {
	mu   sync.Mutex
	jobs map[string]int
	puts []string
}

func (p *priorityServer) handler(t *testing.T) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/jobs/{id}", func(w http.ResponseWriter, r *http.Request) {
		p.mu.Lock()
		defer p.mu.Unlock()
		prio, ok := p.jobs[r.PathValue("id")]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":"no such job"}`))
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"id": r.PathValue("id"), "name": "Show.S01E01", "status": "queued", "priority": prio})
	})
	mux.HandleFunc("PUT /api/v1/jobs/{id}/priority", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Content-Type") != "application/json" {
			t.Errorf("content type %q", r.Header.Get("Content-Type"))
		}
		var body struct {
			Priority *int `json:"priority"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Priority == nil {
			w.WriteHeader(http.StatusUnprocessableEntity)
			return
		}
		p.mu.Lock()
		defer p.mu.Unlock()
		id := r.PathValue("id")
		if _, ok := p.jobs[id]; !ok {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":"no such job"}`))
			return
		}
		p.jobs[id] = *body.Priority
		p.puts = append(p.puts, id)
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "priority": *body.Priority})
	})
	return mux
}

func TestJobPriorityReadsAndSetsRunnerPriority(t *testing.T) {
	ps := &priorityServer{jobs: map[string]int{"7": 50}}
	srv := httptest.NewServer(ps.handler(t))
	defer srv.Close()
	c := New(ports.ClientConfig{Type: "nzbd", URL: srv.URL, Password: "tok"})

	got, found, err := c.JobPriority(t.Context(), "7")
	if err != nil || !found || got != 50 {
		t.Fatalf("read: %d %v %v", got, found, err)
	}
	if applied, err := c.SetJobPriority(t.Context(), "7", 100); err != nil || !applied {
		t.Fatalf("set: %v %v", applied, err)
	}
	if got, _, _ := c.JobPriority(t.Context(), "7"); got != 100 {
		t.Fatalf("the job now runs at 100: %d", got)
	}
	// A job that left the queue (or a change Runner refused: also 404): not
	// applied, and not an error.
	if _, found, err := c.JobPriority(t.Context(), "8"); err != nil || found {
		t.Fatalf("a job gone from the queue is not found: %v %v", found, err)
	}
	if applied, err := c.SetJobPriority(t.Context(), "8", 100); err != nil || applied {
		t.Fatalf("a 404 is not applied and not an error: %v %v", applied, err)
	}
	if _, _, err := c.JobPriority(t.Context(), "nope"); err == nil {
		t.Fatal("a bad handle is refused before any request")
	}
	if len(ps.puts) != 1 {
		t.Fatalf("one write reached Runner: %v", ps.puts)
	}
}
