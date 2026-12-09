package resources

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/httputil"
	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/identity"
)

// waitForChange constants (P9b spec section 3).
const (
	// waitForChangeEnv is the canary switch. Read at request time so the
	// canary can be flipped without a restart; unset or any value other
	// than "true" keeps the route disabled (404 = "route not found" while
	// disabled, per the spec's "404/501" allowance).
	waitForChangeEnv = "AGENTTEAMS_WAIT_FOR_CHANGE_ENABLED"
	// waitForChangeDefaultTimeout is used when the request omits a valid
	// timeout value.
	waitForChangeDefaultTimeout = 30 * time.Second
	// waitForChangeMaxTimeout is the hard server-side clamp.
	waitForChangeMaxTimeout = 60 * time.Second
	// waitForChangePollInterval is the short-poll granularity. The spec
	// caps it at 250 ms; we never block longer than this between checks.
	waitForChangePollInterval = 250 * time.Millisecond
)

// WaitForChangeResponse is the workers.waitForChange envelope (spec
// section 3). Workers is the same visible-row construction as
// workers.list fields=all.
type WaitForChangeResponse struct {
	Changed  bool             `json:"changed"`
	Workers  []WorkerResponse `json:"workers"`
	Version  int64            `json:"version"`
	TimedOut bool             `json:"timed_out"`
}

// waitForChangeEnvEnabled reports whether the canary env is "true"
// (case-insensitive, trimmed).
func waitForChangeEnvEnabled() bool {
	return strings.EqualFold(strings.TrimSpace(os.Getenv(waitForChangeEnv)), "true")
}

// visibleWorkerRows returns the caller-visible worker rows for the given
// optional team filter: store list (name-ASC) -> membership enrichment ->
// team reduction -> authorization filter. It mirrors listWorkersCore's
// row pipeline exactly, so waitForChange and workers.list always agree
// on visibility.
func (h *Handler) visibleWorkerRows(ctx context.Context, caller *identity.Identity, teamParam string) ([]*Worker, error) {
	filter := ListFilter{TeamSlug: teamParam}
	if h.Memberships != nil {
		// Same authority note as listWorkersCore: the membership table is
		// the authority for team membership; filter after enrichment.
		filter.TeamSlug = ""
	}
	rows, err := h.Store.List(ctx, filter)
	if err != nil {
		return nil, err
	}
	if h.Memberships != nil {
		h.enrichMemberships(ctx, rows)
		if teamParam != "" {
			filtered := rows[:0]
			for _, worker := range rows {
				if worker.EffectiveTeam() == teamParam {
					filtered = append(filtered, worker)
				}
			}
			rows = filtered
		}
	}
	return FilterList(caller, rows), nil
}

// versionFingerprint sums the Version counters of the visible rows. Row
// versions only increase, so any row update, addition, or removal shifts
// the sum; spec-only edits also bump their row version and therefore also
// report changed=true (documented superset semantics: no false
// negatives, possible false positives).
func versionFingerprint(rows []*Worker) int64 {
	var sum int64
	for _, row := range rows {
		sum += row.Version
	}
	return sum
}

// waitForChange serves GET /api/v1/workers:waitForChange (P9b spec section
// 3). Bounded long-poll: short-poll the visible-row fingerprint every 250
// ms until it moves past since_version or the deadline (default 30 s,
// hard-clamped to 60 s) is reached. Side-effect-free and idempotent;
// auth/scope semantics identical to workers.list; a client disconnect
// releases the request immediately.
func (h *Handler) waitForChange(w http.ResponseWriter, r *http.Request) {
	caller := identity.FromContext(r.Context())
	if caller == nil {
		h.fail(w, r, nil, "workers.waitForChange", http.StatusUnauthorized, httputil.CodeUnauthenticated, "invalid or missing bearer token")
		return
	}
	if !CanList(caller) {
		h.fail(w, r, caller, "workers.waitForChange", http.StatusForbidden, httputil.CodeForbidden,
			fmt.Sprintf("authorization denied: %s cannot wait for worker changes", caller.Role))
		return
	}
	if !waitForChangeEnvEnabled() {
		h.fail(w, r, caller, "workers.waitForChange", http.StatusNotFound, httputil.CodeNotFound,
			"route not found: workers.waitForChange is disabled (canary "+waitForChangeEnv+" is off)")
		return
	}

	rawSince := r.URL.Query().Get("since_version")
	if rawSince == "" {
		h.fail(w, r, caller, "workers.waitForChange", http.StatusBadRequest, httputil.CodeInvalidRequest, "since_version is required")
		return
	}
	sinceVersion, err := strconv.ParseInt(rawSince, 10, 64)
	if err != nil || sinceVersion < 0 {
		h.fail(w, r, caller, "workers.waitForChange", http.StatusBadRequest, httputil.CodeInvalidRequest, "since_version must be a non-negative integer")
		return
	}

	timeout := waitForChangeDefaultTimeout
	if rawTimeout := r.URL.Query().Get("timeout"); rawTimeout != "" {
		secs, perr := strconv.Atoi(rawTimeout)
		if perr == nil && secs > 0 {
			timeout = time.Duration(secs) * time.Second
			if timeout > waitForChangeMaxTimeout {
				timeout = waitForChangeMaxTimeout // server-side clamp (spec section 3)
			}
		}
		// unparseable or non-positive values fall back to the default
	}

	teamParam := r.URL.Query().Get("team")

	snap, sum, err := h.workerSnapshot(r.Context(), caller, teamParam)
	if err != nil {
		h.logger().Error("wait_for_change snapshot failed", "err", err, "request_id", httputil.RequestID(r))
		h.fail(w, r, caller, "workers.waitForChange", http.StatusInternalServerError, httputil.CodeInternal, "wait for change: internal error")
		return
	}

	if sum != sinceVersion {
		h.respondWait(w, r, true, false, snap, sum)
		return
	}

	deadline := time.Now().Add(timeout)
	ticker := time.NewTicker(waitForChangePollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-r.Context().Done():
			return // client disconnected: release without a response
		case <-ticker.C:
			snap, sum, err = h.workerSnapshot(r.Context(), caller, teamParam)
			if err != nil {
				// A transient store error mid-wait must not drop the waiter:
				// keep polling until the deadline, failing only at the end.
				h.logger().Warn("wait_for_change snapshot retry", "err", err, "request_id", httputil.RequestID(r))
				if time.Now().After(deadline) {
					h.fail(w, r, caller, "workers.waitForChange", http.StatusInternalServerError, httputil.CodeInternal, "wait for change: internal error")
					return
				}
				continue
			}
			if sum != sinceVersion {
				h.respondWait(w, r, true, false, snap, sum)
				return
			}
			if time.Now().After(deadline) {
				h.respondWait(w, r, false, true, snap, sum)
				return
			}
		}
	}
}

// respondWait renders the wait response with ETag/If-None-Match handling:
// a matching If-None-Match on the no-change path yields 304.
func (h *Handler) respondWait(w http.ResponseWriter, r *http.Request, changed, timedOut bool, snapshot []WorkerResponse, fingerprint int64) {
	body := WaitForChangeResponse{Changed: changed, Workers: snapshot, Version: fingerprint, TimedOut: timedOut}
	b, merr := json.Marshal(body)
	etag := ""
	if merr == nil {
		sum := sha256.Sum256(b)
		etag = "\"" + hex.EncodeToString(sum[:8]) + "\""
	}
	if etag != "" {
		w.Header().Set("ETag", etag)
	}
	w.Header().Set("Vary", "Authorization")
	if !changed && etag != "" && matchETag(r.Header.Get("If-None-Match"), etag) {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	httputil.WriteJSON(w, http.StatusOK, body)
}

// workerSnapshot returns the visible-row construction (same as
// workers.list fields=all) plus its fingerprint.
func (h *Handler) workerSnapshot(ctx context.Context, caller *identity.Identity, teamParam string) ([]WorkerResponse, int64, error) {
	rows, err := h.visibleWorkerRows(ctx, caller, teamParam)
	if err != nil {
		return nil, 0, err
	}
	out := make([]WorkerResponse, 0, len(rows))
	for _, worker := range rows {
		resp := worker.Response(caller)
		if caller.IsWorkerScoped() {
			SanitizeMCPForL3(&resp)
		}
		out = append(out, resp)
	}
	return out, versionFingerprint(rows), nil
}

// matchETag reports whether the If-None-Match header matches etag. The
// header may carry a comma-separated list or the "*" wildcard.
func matchETag(ifNoneMatch, etag string) bool {
	if ifNoneMatch == "" {
		return false
	}
	for part := range strings.SplitSeq(ifNoneMatch, ",") {
		if strings.TrimSpace(part) == "*" || strings.TrimSpace(part) == etag {
			return true
		}
	}
	return false
}
