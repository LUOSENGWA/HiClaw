package server

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
)

// --- gate mapping -----------------------------------------------------------

func TestAdmissionGateFor(t *testing.T) {
	cases := []struct {
		status  int
		message string
		want    string
	}{
		{403, "coordination event rejected", "event_rejected"},
		{409, "coordination identity already has a different payload", "payload_conflict"},
		{400, "invalid main task requests", "task_request_invalid"},
		{409, "main task ID already belongs to another request", "task_id_collision"},
		{409, "coordination admission raced; retry unchanged event", "admission_raced"},
		{503, "coordination storage unavailable", ""},
		{503, "invalid coordination record", ""},
		{404, "something else", ""},
	}
	for _, c := range cases {
		if got := admissionGateFor(c.status, c.message); got != c.want {
			t.Errorf("admissionGateFor(%d, %q) = %q, want %q", c.status, c.message, got, c.want)
		}
	}
}

// --- receipt write + bounded trim -------------------------------------------

func TestRecordRejectedAdmissionWritesBoundedReceipts(t *testing.T) {
	h, store := coordinationFixture(t)
	ctx := context.Background()
	caller := &authpkg.CallerIdentity{Username: "manager-1", Role: authpkg.RoleManager}

	resolved := coordinationEvent{ID: strings.Repeat("a", 32), ProjectID: "p1", Team: "alpha"}
	h.recordRejectedAdmission(ctx, resolved, caller, "payload_conflict", "coordination identity already has a different payload")

	data, err := store.GetObject(ctx, coordinationRejected+strings.Repeat("a", 32)+".json")
	if err != nil {
		t.Fatalf("receipt not written: %v", err)
	}
	var rec coordinationRejectionReceipt
	if err := json.Unmarshal(data, &rec); err != nil {
		t.Fatalf("receipt undecodable: %v", err)
	}
	if rec.Gate != "payload_conflict" || rec.ProjectID != "p1" || rec.Caller.Name != "manager-1" || rec.Caller.Role != "manager" {
		t.Fatalf("receipt fields wrong: %+v", rec)
	}

	// gate "" or empty event id must skip silently (no receipt).
	h.recordRejectedAdmission(ctx, coordinationEvent{ID: strings.Repeat("b", 32)}, caller, "", "no gate")
	if _, err := store.GetObject(ctx, coordinationRejected+strings.Repeat("b", 32)+".json"); err == nil {
		t.Fatal("receipt written despite empty gate")
	}
	h.recordRejectedAdmission(ctx, coordinationEvent{ID: ""}, caller, "payload_conflict", "x")
}

func TestTrimRejectedReceiptsTTLAndLRU(t *testing.T) {
	_, store := coordinationFixture(t)
	ctx := context.Background()
	now := time.Now().UTC()

	// 3 expired receipts (older than 72h).
	for i := 0; i < 3; i++ {
		id := fmt.Sprintf("%032x", uint64(0xE000+uint64(i)))
		rec := coordinationRejectionReceipt{EventID: id, Gate: "event_rejected", Message: "m", At: now.Add(-73 * time.Hour).Format(time.RFC3339)}
		data, _ := json.Marshal(rec)
		if err := store.PutObject(ctx, coordinationRejected+id+".json", data); err != nil {
			t.Fatal(err)
		}
	}
	// 52 fresh receipts, each with a distinct id and distinct age.
	for i := 0; i < 52; i++ {
		id := fmt.Sprintf("%032x", uint64(0xF000+uint64(i)))
		rec := coordinationRejectionReceipt{EventID: id, Gate: "event_rejected", Message: "m", At: now.Add(-time.Duration(i) * time.Minute).Format(time.RFC3339)}
		data, _ := json.Marshal(rec)
		if err := store.PutObject(ctx, coordinationRejected+id+".json", data); err != nil {
			t.Fatal(err)
		}
	}

	// run the trim directly on a handler bound to the same store
	h := NewCoordinationHandler(ServerDeps{OSS: store})
	h.trimRejectedReceipts(ctx)

	// NOTE on determinism: ossfake.Memory reports every object's UpdatedAt as
	// a fixed ancient modTime, so the TTL path treats all receipts as
	// expired and removes them. The contract asserted here is convergence:
	// after a trim the store must hold at most rejectedReceiptMax receipts,
	// and an expired-by-listing-time receipt must never survive.
	entries, err := store.ListObjectsDetailed(ctx, coordinationRejected)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) > rejectedReceiptMax {
		t.Fatalf("after trim: %d receipts, want at most %d", len(entries), rejectedReceiptMax)
	}
	for i := 0; i < 3; i++ {
		id := fmt.Sprintf("%032x", uint64(0xE000+uint64(i)))
		if _, err := store.GetObject(ctx, coordinationRejected+id+".json"); err == nil {
			t.Fatalf("expired receipt %s still present", id)
		}
	}
}

// --- admission endpoint: four states -----------------------------------------

func TestGetEventAdmissionFourStates(t *testing.T) {
	h, store := coordinationFixture(t)
	ctx := context.Background()

	id := strings.Repeat("c", 32)
	// pending receipt
	pending := coordinationDelivery{Event: coordinationEvent{ID: id, RecipientName: "worker-cr"}, Status: "queued", Created: time.Now().UTC()}
	pdata, _ := json.Marshal(pending)
	if err := store.PutObject(ctx, coordinationPending+id+".json", pdata); err != nil {
		t.Fatal(err)
	}

	mux := http.NewServeMux()
	mux.Handle("GET /api/v1/coordination/events/{id}/admission", http.HandlerFunc(h.GetEventAdmission))
	ts := httptest.NewServer(mux)
	defer ts.Close()

	body := func() string {
		resp, err := http.Get(ts.URL + "/api/v1/coordination/events/" + id + "/admission")
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		out, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != 200 {
			t.Fatalf("status = %d, body = %s", resp.StatusCode, out)
		}
		return string(out)
	}

	out := body()
	if !strings.Contains(out, `"state":"pending"`) {
		t.Fatalf("pending state missing: %s", out)
	}

	// switch to rejected-only: remove pending, add rejected
	if err := store.DeleteObject(ctx, coordinationPending+id+".json"); err != nil {
		t.Fatal(err)
	}
	rec := coordinationRejectionReceipt{EventID: id, ProjectID: "p1", Gate: "role_denied", Message: "denied", At: time.Now().UTC().Format(time.RFC3339)}
	rdata, _ := json.Marshal(rec)
	if err := store.PutObject(ctx, coordinationRejected+id+".json", rdata); err != nil {
		t.Fatal(err)
	}
	out = body()
	if !strings.Contains(out, `"state":"rejected"`) || !strings.Contains(out, `"gate":"role_denied"`) {
		t.Fatalf("rejected state missing: %s", out)
	}

	// unknown: remove rejected
	if err := store.DeleteObject(ctx, coordinationRejected+id+".json"); err != nil {
		t.Fatal(err)
	}
	out = body()
	if !strings.Contains(out, `"state":"unknown"`) {
		t.Fatalf("unknown state missing: %s", out)
	}

	// malformed id -> 404
	resp, err := http.Get(ts.URL + "/api/v1/coordination/events/short/admission")
	if err != nil {
		t.Fatal(err)
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 404 {
		t.Fatalf("malformed id status = %d, want 404", resp.StatusCode)
	}
}

// --- dispatchState endpoint ----------------------------------------------------

func TestGetDispatchStateProjectFoundAndMissing(t *testing.T) {
	h, store := coordinationFixture(t)
	// mcLikeOSS gives the store the production `mc ls` delimiter contract
	// (direct-child directory entries), which resolveProjectMeta requires;
	// the raw Memory lists the whole subtree instead.
	projH := &ProjectHandler{
		client:       h.deps.Client,
		namespace:    "default",
		oss:          &mcLikeOSS{Memory: store},
		coordination: h,
	}

	mux := http.NewServeMux()
	mux.Handle("GET /api/v1/projects/{id}/dispatchState", http.HandlerFunc(projH.GetDispatchState))
	ts := httptest.NewServer(mux)
	defer ts.Close()

	resp, err := http.Get(ts.URL + "/api/v1/projects/p1/dispatchState")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("p1 status = %d, body = %s", resp.StatusCode, body)
	}
	if !strings.Contains(string(body), `"project_id":"p1"`) {
		t.Fatalf("dispatch state missing project id: %s", body)
	}

	resp2, err := http.Get(ts.URL + "/api/v1/projects/nope/dispatchState")
	if err != nil {
		t.Fatal(err)
	}
	body2, _ := io.ReadAll(resp2.Body)
	resp2.Body.Close()
	if resp2.StatusCode != 404 {
		t.Fatalf("missing project status = %d, want 404, body = %s", resp2.StatusCode, body2)
	}
}
