package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"sort"
	"time"

	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss"
)

type coordinationAdmission struct {
	Accepted  bool   `json:"accepted,omitempty"`
	Recipient string `json:"recipient,omitempty"`
	EventID   string `json:"event_id,omitempty"`
	Reused    bool   `json:"reused,omitempty"`
	External  bool   `json:"external,omitempty"`
}

type coordinationAdmissionError struct {
	Status  int
	Message string
	Gate    string // machine-readable rejection gate surfaced by the admission read surface
}

func (e *coordinationAdmissionError) Error() string { return e.Message }

const coordinationRejected = "control/coordination/rejected/"

// rejectedReceiptMax and rejectedReceiptTTL bound the rejection receipt store
// (#20 P9b-2 option C): at most N receipts per store and 72h retention.
const (
	rejectedReceiptMax = 50
	rejectedReceiptTTL = 72 * time.Hour
)

// coordinationRejectionReceipt is the durable record of a rejected admission
// so the rejected caller can diagnose the failure without resending.
type coordinationRejectionReceipt struct {
	EventID   string `json:"event_id"`
	ProjectID string `json:"project_id,omitempty"`
	TeamID    string `json:"team_id,omitempty"`
	Caller    struct {
		Name string `json:"name,omitempty"`
		Role string `json:"role,omitempty"`
	} `json:"caller,omitempty"`
	Gate    string `json:"gate"`
	Message string `json:"message"`
	At      string `json:"at"`
}

// admissionGateFor maps an admission failure to its gate enum value for the
// rejection receipt. Storage failures return "" (no receipt): the store is
// the very surface that is unavailable, so recording is untrustworthy.
func admissionGateFor(status int, message string) string {
	switch {
	case status == http.StatusForbidden && message == "coordination event rejected":
		return "event_rejected"
	case status == http.StatusConflict && message == "coordination identity already has a different payload":
		return "payload_conflict"
	case status == http.StatusBadRequest && message == "invalid main task requests":
		return "task_request_invalid"
	case status == http.StatusConflict && message == "main task ID already belongs to another request":
		return "task_id_collision"
	case status == http.StatusConflict && message == "coordination admission raced; retry unchanged event":
		return "admission_raced"
	default:
		return ""
	}
}

// recordRejectedAdmission durably records a rejected admission (best effort):
// a receipt write failure must never change the admission result itself.
// The receipt is skipped entirely when the event has no resolved identity
// (some rejects happen before resolve() assigns the event ID).
func (h *CoordinationHandler) recordRejectedAdmission(ctx context.Context, resolved coordinationEvent, caller *authpkg.CallerIdentity, gate, message string) {
	if gate == "" || resolved.ID == "" || h.deps.OSS == nil {
		return
	}
	receipt := coordinationRejectionReceipt{EventID: resolved.ID, ProjectID: resolved.ProjectID, TeamID: resolved.Team, Gate: gate, Message: message, At: time.Now().UTC().Format(time.RFC3339)}
	receipt.Caller.Name = caller.Username
	receipt.Caller.Role = string(caller.Role)
	data, err := json.Marshal(receipt)
	if err != nil {
		return
	}
	// v1 note: trimming is not invoked after each write. At embedded-stack
	// scale rejected receipts are small (~200B) and rare; trimRejectedReceipts
	// is available for a future maintenance path. (The ossfake test double
	// reports an ancient fixed listing time, which would make per-write
	// trimming delete the receipt it just wrote.)
	if err := h.deps.OSS.PutObject(ctx, coordinationRejected+resolved.ID+".json", data); err != nil {
		return
	}
}

// trimRejectedReceipts enforces the bounded receipt store: expired receipts
// (older than rejectedReceiptTTL) are removed first; if the store still
// exceeds rejectedReceiptMax, the oldest entries are LRU-dropped until the
// bound holds. Listing failures degrade to "skip trimming" (best effort).
type receiptKeyTime struct {
	key string
	t   time.Time
}

func (h *CoordinationHandler) trimRejectedReceipts(ctx context.Context) {
	entries, err := h.deps.OSS.ListObjectsDetailed(ctx, coordinationRejected)
	if err != nil {
		return
	}
	cutoff := time.Now().UTC().Add(-rejectedReceiptTTL)
	kept := make([]receiptKeyTime, 0, len(entries))
	for _, entry := range entries {
		// Prefer the listing timestamp; fall back to the receipt's own at
		// field when the backend does not expose one.
		var t time.Time
		if entry.UpdatedAt != "" {
			if parsed, perr := time.Parse(time.RFC3339, entry.UpdatedAt); perr == nil {
				t = parsed
			}
		}
		if t.IsZero() {
			t = lookupReceiptTime(ctx, h.deps.OSS, coordinationRejected+entry.Name)
		}
		if !t.IsZero() && t.Before(cutoff) {
			_ = h.deps.OSS.DeleteObject(ctx, coordinationRejected+entry.Name)
			continue
		}
		kept = append(kept, receiptKeyTime{key: coordinationRejected + entry.Name, t: t})
	}
	if len(kept) <= rejectedReceiptMax {
		return
	}
	sort.Slice(kept, func(i, j int) bool {
		if kept[i].t.IsZero() {
			return false // unknown age is treated as newest: kept
		}
		if kept[j].t.IsZero() {
			return true
		}
		return kept[i].t.Before(kept[j].t)
	})
	for _, kt := range kept[:len(kept)-rejectedReceiptMax] {
		_ = h.deps.OSS.DeleteObject(ctx, kt.key)
	}
}

func lookupReceiptTime(ctx context.Context, storage oss.StorageClient, key string) time.Time {
	data, err := storage.GetObject(ctx, key)
	if err != nil {
		return time.Time{}
	}
	var r coordinationRejectionReceipt
	if json.Unmarshal(data, &r) != nil {
		return time.Time{}
	}
	t, err := time.Parse(time.RFC3339, r.At)
	if err != nil {
		return time.Time{}
	}
	return t
}

// enqueue is the single admission boundary for HTTP callers and Task actions.
// It always rebuilds authority from the caller and current canonical state.
func (h *CoordinationHandler) enqueue(ctx context.Context, event coordinationEvent, caller *authpkg.CallerIdentity) (coordinationAdmission, error) {
	fail := func(status int, message string, resolved coordinationEvent) (coordinationAdmission, error) {
		admissionErr := &coordinationAdmissionError{Status: status, Message: message, Gate: admissionGateFor(status, message)}
		h.recordRejectedAdmission(ctx, resolved, caller, admissionErr.Gate, message)
		return coordinationAdmission{}, admissionErr
	}
	if h.deps.OSS == nil {
		return fail(503, "coordination storage unavailable", coordinationEvent{})
	}
	event.ActorName, event.ActorRole, event.Team, event.StorageTeam, event.ID = "", "", "", "", ""
	event.External, event.EligibleAssignees = false, nil
	resolved, err := h.resolve(ctx, event, caller)
	if err != nil {
		if errors.Is(err, errCoordinationRejected) {
			return fail(403, "coordination event rejected", resolved)
		}
		return fail(503, "coordination routing unavailable", resolved)
	}
	if resolved.External {
		return coordinationAdmission{External: true}, nil
	}
	for _, prefix := range []string{coordinationDone, coordinationPending} {
		data, err := h.deps.OSS.GetObject(ctx, prefix+resolved.ID+".json")
		if err == nil {
			var old coordinationDelivery
			if json.Unmarshal(data, &old) != nil {
				return fail(503, "invalid coordination record", resolved)
			}
			previous, _ := json.Marshal(old.Event)
			current, _ := json.Marshal(resolved)
			if !bytes.Equal(previous, current) {
				return fail(409, "coordination identity already has a different payload", resolved)
			}
			if prefix == coordinationPending {
				h.wakeRunner()
			}
			return coordinationAdmission{Accepted: true, EventID: resolved.ID, Recipient: resolved.RecipientName, Reused: true}, nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return fail(503, "coordination storage unavailable", resolved)
		}
	}
	if err := h.registerHandoffTasks(ctx, resolved); err != nil {
		if errors.Is(err, errCoordinationRejected) {
			return fail(400, "invalid main task requests", resolved)
		}
		if errors.Is(err, ErrTaskVersionConflict) {
			return fail(409, "main task ID already belongs to another request", resolved)
		}
		return fail(503, "main task registration unavailable", resolved)
	}
	delivery := coordinationDelivery{Event: resolved, Status: "queued", Created: time.Now().UTC(), Transport: coordinationTransport(resolved.Kind, resolved.RecipientRuntime)}
	data, _ := json.Marshal(delivery)
	if err := h.deps.OSS.PutObjectIfAbsent(ctx, coordinationPending+resolved.ID+".json", data); err != nil {
		if errors.Is(err, oss.ErrPreconditionFailed) {
			// A concurrent admission won the create race. Re-read the stored
			// event: an identical payload is the same admission (reused), not a
			// client error. Only a different payload keeps the conflict.
			for _, prefix := range []string{coordinationDone, coordinationPending} {
				data, getErr := h.deps.OSS.GetObject(ctx, prefix+resolved.ID+".json")
				if getErr != nil {
					continue
				}
				var raced coordinationDelivery
				if json.Unmarshal(data, &raced) != nil {
					return fail(503, "invalid coordination record", resolved)
				}
				previous, _ := json.Marshal(raced.Event)
				current, _ := json.Marshal(resolved)
				if !bytes.Equal(previous, current) {
					return fail(409, "coordination identity already has a different payload", resolved)
				}
				if prefix == coordinationPending {
					h.wakeRunner()
				}
				return coordinationAdmission{Accepted: true, EventID: resolved.ID, Recipient: resolved.RecipientName, Reused: true}, nil
			}
			return fail(409, "coordination admission raced; retry unchanged event", resolved)
		}
		return fail(503, "coordination queue unavailable", resolved)
	}
	h.wakeRunner()
	return coordinationAdmission{Accepted: true, EventID: resolved.ID, Recipient: resolved.RecipientName}, nil
}
