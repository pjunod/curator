package notify

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// Cinema's disk report is read with the key as a bearer; the refusals an
// operator can fix say what to fix, and anything else names the status.
func TestPlurxSystemIO(t *testing.T) {
	status := http.StatusOK
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/system/io" || r.Header.Get("Authorization") != "Bearer plx_reader" {
			http.Error(w, "wrong request", http.StatusTeapot)
			return
		}
		w.WriteHeader(status)
		_, _ = w.Write([]byte(`{"app":"cinema","devices":[],"claims":[]}`))
	}))
	defer srv.Close()
	p := &Plurx{URL: srv.URL + "/", APIKey: "plx_reader"}

	raw, err := p.SystemIO(context.Background())
	if err != nil || !strings.Contains(string(raw), `"app":"cinema"`) {
		t.Fatalf("SystemIO = %q, %v", raw, err)
	}
	for code, want := range map[int]string{
		http.StatusForbidden:           "allow system:read",
		http.StatusUnauthorized:        "allow system:read",
		http.StatusNotFound:            "does not report disk activity yet",
		http.StatusInternalServerError: "cinema returned 500",
	} {
		status = code
		if _, err := p.SystemIO(context.Background()); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%d: err = %v, want %q", code, err, want)
		}
	}
	if _, err := (&Plurx{URL: srv.URL}).SystemIO(context.Background()); err == nil {
		t.Error("a missing key is refused before any request")
	}
	srv.Close()
	if _, err := p.SystemIO(context.Background()); err == nil || !strings.Contains(err.Error(), "cannot reach Cinema") {
		t.Errorf("unreachable: %v", err)
	}
}
