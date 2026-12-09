package resources

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/identity"
)

func discardLog() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

// setWaitCanary pins the canary env for the duration of the test.
func setWaitCanary(t *testing.T, value string) {
	t.Helper()
	t.Setenv(waitForChangeEnv, value)
}

// newWaitMux mounts the wait route on a fresh mux (mirrors Handler.Register).
func newWaitMux(h *Handler) *http.ServeMux {
	m := http.NewServeMux()
	m.HandleFunc("GET /api/v1/workers:waitForChange", h.waitForChange)
	return m
}

func waitRequest(t *testing.T, m *http.ServeMux, caller *identity.Identity, target string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, target, nil)
	if caller != nil {
		req = req.WithContext(identity.WithIdentity(req.Context(), caller))
	}
	rr := httptest.NewRecorder()
	m.ServeHTTP(rr, req)
	return rr
}

func TestWaitForChangeDisabledByDefault(t *testing.T) {
	setWaitCanary(t, "")
	h := &Handler{Store: newFakeStore(&Worker{Name: "w1", Version: 1}), Log: discardLog()}
	rr := waitRequest(t, newWaitMux(h), adminID(), "/api/v1/workers:waitForChange?since_version=0")
	if rr.Code != http.StatusNotFound {
		t.Fatalf("canary off must be 404, got %d (%s)", rr.Code, rr.Body.String())
	}
}

func TestWaitForChangeUnauthenticated(t *testing.T) {
	setWaitCanary(t, "true")
	h := &Handler{Store: newFakeStore(&Worker{Name: "w1", Version: 1}), Log: discardLog()}
	rr := waitRequest(t, newWaitMux(h), nil, "/api/v1/workers:waitForChange?since_version=0")
	if rr.Code != http.StatusUnauthorized {
		t.Fatalf("no caller must be 401, got %d", rr.Code)
	}
}

func TestWaitForChangeWorkerRoleForbidden(t *testing.T) {
	setWaitCanary(t, "true")
	h := &Handler{Store: newFakeStore(&Worker{Name: "w1", Version: 1}), Log: discardLog()}
	rr := waitRequest(t, newWaitMux(h), workerID(), "/api/v1/workers:waitForChange?since_version=0")
	if rr.Code != http.StatusForbidden {
		t.Fatalf("worker role must be 403, got %d", rr.Code)
	}
}

func TestWaitForChangeMissingSinceVersion(t *testing.T) {
	setWaitCanary(t, "true")
	h := &Handler{Store: newFakeStore(&Worker{Name: "w1", Version: 1}), Log: discardLog()}
	rr := waitRequest(t, newWaitMux(h), adminID(), "/api/v1/workers:waitForChange")
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("missing since_version must be 400, got %d (%s)", rr.Code, rr.Body.String())
	}
	rr = waitRequest(t, newWaitMux(h), adminID(), "/api/v1/workers:waitForChange?since_version=abc")
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("non-integer since_version must be 400, got %d", rr.Code)
	}
	rr = waitRequest(t, newWaitMux(h), adminID(), "/api/v1/workers:waitForChange?since_version=-1")
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("negative since_version must be 400, got %d", rr.Code)
	}
}

func TestWaitForChangeAlreadyMoved(t *testing.T) {
	setWaitCanary(t, "true")
	h := &Handler{Store: newFakeStore(
		&Worker{Name: "a", Version: 3, ObservedContainerState: "Running"},
		&Worker{Name: "b", Version: 5},
	), Log: discardLog()}
	rr := waitRequest(t, newWaitMux(h), adminID(), "/api/v1/workers:waitForChange?since_version=0")
	if rr.Code != http.StatusOK {
		t.Fatalf("want 200, got %d (%s)", rr.Code, rr.Body.String())
	}
	var body WaitForChangeResponse
	if err := json.Unmarshal(rr.Body.Bytes(), &body); err != nil {
		t.Fatalf("bad envelope: %v", err)
	}
	if !body.Changed || body.TimedOut {
		t.Fatalf("changed=%v timedOut=%v, want true/false", body.Changed, body.TimedOut)
	}
	if body.Version != 8 {
		t.Fatalf("version = %d, want 8 (3+5)", body.Version)
	}
	if len(body.Workers) != 2 {
		t.Fatalf("workers len = %d, want 2", len(body.Workers))
	}
	etag := rr.Header().Get("ETag")
	if etag == "" || etag[0] != '"' {
		t.Fatalf("ETag = %q, want quoted hash", etag)
	}
	if rr.Header().Get("Vary") != "Authorization" {
		t.Fatalf("Vary = %q, want Authorization", rr.Header().Get("Vary"))
	}
}

func TestWaitForChangeTimeoutNoChange(t *testing.T) {
	setWaitCanary(t, "true")
	store := newFakeStore(&Worker{Name: "w1", Version: 4, ObservedContainerState: "Running"})
	h := &Handler{Store: store, Log: discardLog()}
	rr := waitRequest(t, newWaitMux(h), adminID(), "/api/v1/workers:waitForChange?since_version=4&timeout=1")
	if rr.Code != http.StatusOK {
		t.Fatalf("want 200, got %d (%s)", rr.Code, rr.Body.String())
	}
	var body WaitForChangeResponse
	if err := json.Unmarshal(rr.Body.Bytes(), &body); err != nil {
		t.Fatalf("bad envelope: %v", err)
	}
	if body.Changed || !body.TimedOut {
		t.Fatalf("changed=%v timedOut=%v, want false/true", body.Changed, body.TimedOut)
	}
	if body.Version != 4 {
		t.Fatalf("version = %d, want 4", body.Version)
	}
	// workers snapshot must be present (client refresh helper).
	if len(body.Workers) != 1 || body.Workers[0].Name != "w1" {
		t.Fatalf("timeout snapshot workers = %+v, want [w1]", body.Workers)
	}
}

// bumpVersion mutates a stored row's Version under the fake lock to
// simulate a write landing mid-wait.
func bumpVersion(t *testing.T, store *fakeStore, name string, v int64) {
	t.Helper()
	store.mu.Lock()
	defer store.mu.Unlock()
	row, ok := store.rows[name]
	if !ok {
		t.Fatalf("row %q not seeded", name)
	}
	row.Version = v
}

func TestWaitForChangeDetectsMidWaitChange(t *testing.T) {
	setWaitCanary(t, "true")
	store := newFakeStore(&Worker{Name: "w1", Version: 4, ObservedContainerState: "Running"})
	h := &Handler{Store: store, Log: discardLog()}

	go func() {
		time.Sleep(400 * time.Millisecond)
		bumpVersion(t, store, "w1", 5)
	}()

	rr := waitRequest(t, newWaitMux(h), adminID(), "/api/v1/workers:waitForChange?since_version=4&timeout=5")
	if rr.Code != http.StatusOK {
		t.Fatalf("want 200, got %d (%s)", rr.Code, rr.Body.String())
	}
	var body WaitForChangeResponse
	if err := json.Unmarshal(rr.Body.Bytes(), &body); err != nil {
		t.Fatalf("bad envelope: %v", err)
	}
	if !body.Changed || body.TimedOut {
		t.Fatalf("changed=%v timedOut=%v, want true/false", body.Changed, body.TimedOut)
	}
	if body.Version != 5 {
		t.Fatalf("version = %d, want 5", body.Version)
	}
}

func TestWaitForChangeClientDisconnectReleases(t *testing.T) {
	setWaitCanary(t, "true")
	store := newFakeStore(&Worker{Name: "w1", Version: 4})
	h := &Handler{Store: store, Log: discardLog()}

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(300 * time.Millisecond)
		cancel()
	}()

	done := make(chan struct{})
	go func() {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/workers:waitForChange?since_version=4&timeout=30", nil)
		req = req.WithContext(identity.WithIdentity(ctx, adminID()))
		rr := httptest.NewRecorder()
		newWaitMux(h).ServeHTTP(rr, req)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("handler did not release on client context cancel")
	}
}

// TestWaitForChangeScopedVisibility mirrors workers.list scoping: an L3
// worker-scoped human sees only its accessible workers in the fingerprint.
func TestWaitForChangeScopedVisibility(t *testing.T) {
	setWaitCanary(t, "true")
	h := &Handler{Store: newFakeStore(
		&Worker{Name: "w1", Version: 10, ObservedContainerState: "Running"},
		&Worker{Name: "w2", Version: 20},
	), Log: discardLog()}
	caller := &identity.Identity{Role: identity.RoleHuman, Username: "h-l3", AccessibleWorkers: []string{"w1"}}
	rr := waitRequest(t, newWaitMux(h), caller, "/api/v1/workers:waitForChange?since_version=0")
	if rr.Code != http.StatusOK {
		t.Fatalf("want 200, got %d (%s)", rr.Code, rr.Body.String())
	}
	var body WaitForChangeResponse
	if err := json.Unmarshal(rr.Body.Bytes(), &body); err != nil {
		t.Fatalf("bad envelope: %v", err)
	}
	if body.Version != 10 {
		t.Fatalf("scoped version = %d, want 10 (w1 only)", body.Version)
	}
	if len(body.Workers) != 1 || body.Workers[0].Name != "w1" {
		t.Fatalf("scoped workers = %+v, want [w1]", body.Workers)
	}
}
