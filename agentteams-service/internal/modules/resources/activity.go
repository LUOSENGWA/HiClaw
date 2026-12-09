package resources

import "strings"

// Activity is the P9b activity read model (spec section 2 of
// P9b-wait-for-change-activity-规格草案-20261208.md). It is derived from the
// existing res.workers row; no schema change is required.
type Activity struct {
	// State is one of the ActivityState* constants below. v1 derives only
	// running/idle/sleeping/stopped from observable row data; the
	// waiting_for_change state is reserved (it needs the task-flow
	// condition the row does not yet carry).
	State string `json:"state"`
	// Since approximates the time the worker entered the current state
	// with lastActiveAt: the row stores no per-state transition times in
	// v1, so the last observed-activity timestamp is the closest bound.
	Since string `json:"since,omitempty"`
	// LastSeen is the worker's most recent heartbeat/observation.
	LastSeen string `json:"lastSeen,omitempty"`
	// CurrentTaskUid is the task the worker is executing, or null in v1
	// (the worker-to-active-task cross-reference ships with the
	// notification wiring). The spec marks this field nullable.
	CurrentTaskUid string `json:"currentTaskUid,omitempty"`
	// CurrentEventId is the most recent consumed/emitted event, or null
	// in v1 (same reason as CurrentTaskUid).
	CurrentEventId string `json:"currentEventId,omitempty"`
	// Version is the row's resourceVersion. It increments on every row
	// write, including observed-state writes, so it is a superset of
	// activity-only changes: waitForChange may report changed=true for a
	// spec-only edit, but it can never miss an activity change.
	Version int64 `json:"version"`
}

// Activity state values (spec section 2 enum).
const (
	ActivityStateRunning = "running"
	ActivityStateIdle    = "idle"
	// ActivityStateWaiting is reserved for v1: no observable row data
	// currently distinguishes "waiting on an unsatisfied condition" from
	// idle, so derivation never emits it yet.
	ActivityStateWaiting  = "waiting_for_change"
	ActivityStateSleeping = "sleeping"
	ActivityStateStopped  = "stopped"
)

// DeriveActivity computes the activity read model from the stored row.
//
// State derivation, in priority order:
//  1. container state "running" (observed) with an active task signal
//     (runningTaskCount > 0 or agentStatus "running") -> running
//  2. container state "running" without an active task signal -> idle
//     (agentStatus "disabled" is treated as idle-with-note, not a distinct
//     state: the row carries no condition data for v1)
//  3. container state "sleeping" -> sleeping
//  4. anything else (stopped / not yet observed / observed phase failed)
//     -> stopped
func DeriveActivity(w *Worker) Activity {
	a := Activity{
		State:    ActivityStateStopped,
		Since:    formatTime(w.LastActiveAt),
		LastSeen: formatTime(w.LastActiveAt),
		Version:  w.Version,
	}

	cs := strings.ToLower(strings.TrimSpace(w.ObservedContainerState))
	// Only an explicit running signal maps to the running/idle branch:
	// container state "Running", or (while the container-state column is
	// still empty) observed phase "Running". Pending/Failed/absent phases
	// fall through to stopped: a worker that is not observably running is
	// reported as not-active (documented v1 approximation).
	switch {
	case cs == "running" || (cs == "" && w.ObservedPhase == "Running"):
		busy := (w.RunningTaskCount != nil && *w.RunningTaskCount > 0) ||
			strings.EqualFold(w.AgentStatus, "running")
		if busy {
			a.State = ActivityStateRunning
		} else {
			a.State = ActivityStateIdle
		}
	case cs == "sleeping":
		a.State = ActivityStateSleeping
	default:
		a.State = ActivityStateStopped
	}
	return a
}
