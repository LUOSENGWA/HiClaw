package server

// P9b-2 admission read surface (#20 P9b-wait-for-change-activity spec,
// controller side). Adds two zero-write read endpoints plus the bounded
// rejected-admission receipt store so a rejected caller can diagnose
// "why was my event refused" without resending it:
//
//   GET /api/v1/projects/{id}/dispatchState       - dispatch gate + eligible assignees + last admission
//   GET /api/v1/coordination/events/{id}/admission - single-event admission state (pending/completed/rejected/unknown)
//
// Performance note: the admission scan lists the coordination receipt
// stores and reads each entry (N+1). This is acceptable at embedded-stack
// scale (tens to low hundreds of events); at k8s scale the scan should be
// indexed before it is enabled there.

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"strings"
	"time"

	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/httputil"
	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// GetEventAdmission serves GET /api/v1/coordination/events/{id}:admission.
// The state is read from the durable receipts (pending / completed /
// rejected). An event with no receipt in any store returns 200 with state
// "unknown": it may not have reached the admission boundary yet, or its
// rejected receipt aged out of the bounded retention window. This is the
// honest terminal state and deliberately not a 404.
func (h *CoordinationHandler) GetEventAdmission(w http.ResponseWriter, r *http.Request) {
	if h.deps.OSS == nil {
		writeError(w, http.StatusServiceUnavailable, "coordination storage unavailable")
		return
	}
	id := r.PathValue("id")
	if len(id) != 32 || strings.Trim(id, "0123456789abcdef") != "" {
		writeError(w, http.StatusNotFound, "coordination receipt not found")
		return
	}
	ctx := r.Context()

	// pending receipt: admitted and queued (or being delivered).
	if data, err := h.deps.OSS.GetObject(ctx, coordinationPending+id+".json"); err == nil {
		var d coordinationDelivery
		if json.Unmarshal(data, &d) != nil {
			writeError(w, http.StatusServiceUnavailable, "invalid coordination receipt")
			return
		}
		httputil.WriteJSON(w, http.StatusOK, map[string]any{
			"event_id":  id,
			"state":     "pending",
			"result":    "accepted",
			"recipient": d.Event.RecipientName,
			"external":  d.Event.External,
			"created":   d.Created,
			"error":     d.Error,
		})
		return
	} else if !errors.Is(err, os.ErrNotExist) {
		writeError(w, http.StatusServiceUnavailable, "coordination storage unavailable")
		return
	}

	// completed receipt: delivered to the recipient.
	if data, err := h.deps.OSS.GetObject(ctx, coordinationDone+id+".json"); err == nil {
		var d coordinationDelivery
		if json.Unmarshal(data, &d) != nil {
			writeError(w, http.StatusServiceUnavailable, "invalid coordination receipt")
			return
		}
		httputil.WriteJSON(w, http.StatusOK, map[string]any{
			"event_id":  id,
			"state":     "completed",
			"result":    "accepted",
			"recipient": d.Event.RecipientName,
			"external":  d.Event.External,
			"delivered": d.DeliveredAt,
		})
		return
	} else if !errors.Is(err, os.ErrNotExist) {
		writeError(w, http.StatusServiceUnavailable, "coordination storage unavailable")
		return
	}

	// rejected receipt: durable refusal with machine-readable gate.
	if data, err := h.deps.OSS.GetObject(ctx, coordinationRejected+id+".json"); err == nil {
		var rec coordinationRejectionReceipt
		if json.Unmarshal(data, &rec) != nil {
			writeError(w, http.StatusServiceUnavailable, "invalid coordination receipt")
			return
		}
		httputil.WriteJSON(w, http.StatusOK, map[string]any{
			"event_id":    id,
			"state":       "rejected",
			"result":      "rejected",
			"gate":        rec.Gate,
			"message":     rec.Message,
			"caller":      rec.Caller.Name,
			"caller_role": rec.Caller.Role,
			"at":          rec.At,
		})
		return
	} else if !errors.Is(err, os.ErrNotExist) {
		writeError(w, http.StatusServiceUnavailable, "coordination storage unavailable")
		return
	}

	httputil.WriteJSON(w, http.StatusOK, map[string]any{
		"event_id": id,
		"state":    "unknown",
	})
}

// GetDispatchState serves GET /api/v1/projects/{id}:dispatchState: the
// project's current dispatch configuration, who is eligible to be assigned
// right now (read-time recomputation over the team's registered workers),
// the queued coordination event ids, and the project's most recent admission
// receipt across all three stores. Zero writes.
func (h *ProjectHandler) GetDispatchState(w http.ResponseWriter, r *http.Request) {
	if h.oss == nil {
		httputil.WriteError(w, http.StatusServiceUnavailable, "storage unavailable")
		return
	}
	projectID := r.PathValue("id")
	if projectID == "" {
		httputil.WriteError(w, http.StatusBadRequest, "project id is required")
		return
	}
	ctx := r.Context()
	caller := authpkg.CallerFromContext(ctx)

	prefixes, crToEffective, err := h.teamProjectPrefixes(ctx)
	if err != nil {
		httputil.WriteError(w, http.StatusServiceUnavailable, "team listing unavailable")
		return
	}
	matches, err := h.resolveProjectMeta(ctx, projectID, prefixes, "", caller, crToEffective)
	if err != nil {
		httputil.WriteError(w, http.StatusServiceUnavailable, "project lookup unavailable")
		return
	}
	meta, team, ok := h.resolveSingleProject(w, matches)
	if !ok {
		return // 404/409 already written by the resolver
	}

	state := map[string]any{
		"project_id":    projectID,
		"team":          team,
		"dispatch_mode": meta.DispatchMode,
		"plan_type":     meta.PlanType,
		"status":        meta.Status,
		"eligible_assignees": []string{},
		"queued_event_ids":   []string{},
		"last_admission":     nil,
	}
	state["eligible_assignees"] = h.dispatchEligibleAssignees(ctx, meta.TeamID)
	queued, last := h.dispatchAdmissionScan(ctx, projectID)
	state["queued_event_ids"] = queued
	state["last_admission"] = last

	httputil.WriteJSON(w, http.StatusOK, state)
}

// dispatchEligibleAssignees mirrors the resolve() eligibility scan without
// mutating anything: registered workers of the owning team whose runtime is
// supported and whose Matrix identity is known. Current task occupancy is
// deliberately NOT excluded: the read surface reports eligibility, not
// dispatch decisions.
func (h *ProjectHandler) dispatchEligibleAssignees(ctx context.Context, teamID string) []string {
	names := []string{}
	if teamID == "" {
		return names
	}
	var teams v1beta1.TeamList
	if err := h.client.List(ctx, &teams, client.InNamespace(h.namespace)); err != nil {
		return names
	}
	var tm *v1beta1.Team
	for i := range teams.Items {
		t := &teams.Items[i]
		if t.Name == teamID || t.Spec.EffectiveTeamName(t.Name) == teamID {
			tm = t
			break
		}
	}
	if tm == nil {
		return names
	}
	seen := map[string]bool{}
	for _, member := range tm.Spec.WorkerMembers {
		worker, lookupErr := h.coordination.worker(ctx, member.Name)
		if lookupErr != nil {
			continue
		}
		if !coordinationRuntimeSupported(worker.Spec.Runtime) || worker.Status.MatrixUserID == "" {
			continue
		}
		if !seen[worker.Name] {
			seen[worker.Name] = true
			names = append(names, worker.Name)
		}
	}
	return names
}

// dispatchAdmissionScan collects the project's queued event ids and its most
// recent admission receipt across the pending / completed / rejected stores.
// Receipts without a parseable timestamp never win the "last" comparison.
func (h *ProjectHandler) dispatchAdmissionScan(ctx context.Context, projectID string) ([]string, map[string]any) {
	queued := []string{}
	var last map[string]any
	var lastTime time.Time

	record := func(id string, state, result string, recipient string, at time.Time, extra map[string]any) {
		if last == nil || (at.After(lastTime) && !at.IsZero()) {
			entry := map[string]any{
				"event_id":  id,
				"state":     state,
				"result":    result,
				"recipient": recipient,
				"at":        at.UTC().Format(time.RFC3339),
			}
			for k, v := range extra {
				entry[k] = v
			}
			last = entry
			lastTime = at
		}
	}

	for _, prefix := range []string{coordinationPending, coordinationDone} {
		entries, err := h.oss.ListObjectsDetailed(ctx, prefix)
		if err != nil {
			continue
		}
		for _, entry := range entries {
			data, err := h.oss.GetObject(ctx, prefix+entry.Name)
			if err != nil {
				continue
			}
			var d coordinationDelivery
			if json.Unmarshal(data, &d) != nil || d.Event.ProjectID != projectID {
				continue
			}
			id := strings.TrimSuffix(entry.Name, ".json")
			if prefix == coordinationPending {
				queued = append(queued, id)
				record(id, "pending", "accepted", d.Event.RecipientName, d.Created, nil)
			} else {
				record(id, "completed", "accepted", d.Event.RecipientName, d.DeliveredAt, nil)
			}
		}
	}

	if entries, err := h.oss.ListObjectsDetailed(ctx, coordinationRejected); err == nil {
		for _, entry := range entries {
			data, err := h.oss.GetObject(ctx, coordinationRejected+entry.Name)
			if err != nil {
				continue
			}
			var rec coordinationRejectionReceipt
			if json.Unmarshal(data, &rec) != nil || rec.ProjectID != projectID {
				continue
			}
			at, perr := time.Parse(time.RFC3339, rec.At)
			if perr != nil {
				continue
			}
			record(rec.EventID, "rejected", "rejected", "", at, map[string]any{"gate": rec.Gate, "message": rec.Message})
		}
	}

	return queued, last
}
