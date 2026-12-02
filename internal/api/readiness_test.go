package api

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
)

type fakePinger struct{ err error }

func (f fakePinger) Ping(context.Context) error { return f.err }

func TestReadyzReportsDatabaseState(t *testing.T) {
	// With a reachable database: 200 ready.
	s := NewServer(fakeStrategy{}, fakeSections{}, fakeWaitlist{}).WithReadiness(fakePinger{})
	rec := do(t, s, "GET", "/readyz", "")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"ready"`) {
		t.Fatalf("ready database: got %d %s", rec.Code, rec.Body.String())
	}

	// With an unreachable database: 503, and no internal error text leaks to the caller.
	s = NewServer(fakeStrategy{}, fakeSections{}, fakeWaitlist{}).
		WithReadiness(fakePinger{err: errors.New("dial tcp 10.0.0.5:5432: connection refused")})
	rec = do(t, s, "GET", "/readyz", "")
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("down database: status = %d, want 503", rec.Code)
	}
	if strings.Contains(rec.Body.String(), "10.0.0.5") || !strings.Contains(rec.Body.String(), "not_ready") {
		t.Fatalf("down database: unexpected body %s", rec.Body.String())
	}
}

func TestReadyzWithoutCheckerIsReady(t *testing.T) {
	s := NewServer(fakeStrategy{}, fakeSections{}, fakeWaitlist{})
	if got := do(t, s, "GET", "/readyz", "").Code; got != http.StatusOK {
		t.Fatalf("no checker: status = %d, want 200", got)
	}
}

// Liveness must not depend on the database: a database outage must not make /healthz fail,
// or an orchestrator would restart healthy instances.
func TestHealthzIgnoresDatabase(t *testing.T) {
	s := NewServer(fakeStrategy{}, fakeSections{}, fakeWaitlist{}).
		WithReadiness(fakePinger{err: errors.New("down")})
	if got := do(t, s, "GET", "/healthz", "").Code; got != http.StatusOK {
		t.Fatalf("healthz with database down = %d, want 200", got)
	}
}
