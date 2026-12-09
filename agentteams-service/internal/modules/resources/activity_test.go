package resources

import (
	"testing"
	"time"
)

func TestDeriveActivityState(t *testing.T) {
	cases := []struct {
		name string
		w    Worker
		want string
	}{
		{"container running + task count", Worker{ObservedContainerState: "Running", RunningTaskCount: intPtr(2)}, ActivityStateRunning},
		{"container running + agentStatus running", Worker{ObservedContainerState: "Running", AgentStatus: "running"}, ActivityStateRunning},
		{"container running, no task signal", Worker{ObservedContainerState: "Running"}, ActivityStateIdle},
		{"container running + agentStatus disabled", Worker{ObservedContainerState: "Running", AgentStatus: "disabled"}, ActivityStateIdle},
		{"container running + zero task count", Worker{ObservedContainerState: "Running", RunningTaskCount: intPtr(0)}, ActivityStateIdle},
		{"phase Running fallback (container state empty)", Worker{ObservedPhase: "Running", RunningTaskCount: intPtr(1)}, ActivityStateRunning},
		{"phase Pending, no container state", Worker{ObservedPhase: "Pending"}, ActivityStateStopped},
		{"phase Failed, no container state", Worker{ObservedPhase: "Failed"}, ActivityStateStopped},
		{"container running overrides phase Failed", Worker{ObservedPhase: "Failed", ObservedContainerState: "Running"}, ActivityStateIdle},
		{"container sleeping", Worker{ObservedContainerState: "Sleeping"}, ActivityStateSleeping},
		{"container stopped", Worker{ObservedContainerState: "Stopped"}, ActivityStateStopped},
		{"nothing observed", Worker{}, ActivityStateStopped},
		{"case-insensitive container state", Worker{ObservedContainerState: "running"}, ActivityStateIdle},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := DeriveActivity(&tc.w).State
			if got != tc.want {
				t.Fatalf("state = %q, want %q (row %+v)", got, tc.want, tc.w)
			}
		})
	}
}

func TestDeriveActivityTimestampsAndVersion(t *testing.T) {
	ts := time.Date(2026, 12, 9, 3, 0, 0, 123000000, time.UTC)
	w := &Worker{
		Name:                   "w1",
		ObservedContainerState: "Running",
		LastActiveAt:           &ts,
		Version:                7,
	}
	a := DeriveActivity(w)
	want := ts.UTC().Format(time.RFC3339Nano)
	if a.Since != want || a.LastSeen != want {
		t.Fatalf("since/lastSeen = %q/%q, want %q", a.Since, a.LastSeen, want)
	}
	if a.Version != 7 {
		t.Fatalf("version = %d, want 7", a.Version)
	}

	w2 := &Worker{Name: "w2"} // no LastActiveAt
	a2 := DeriveActivity(w2)
	if a2.Since != "" || a2.LastSeen != "" {
		t.Fatalf("nil LastActiveAt must render empty, got %q/%q", a2.Since, a2.LastSeen)
	}
}

func TestDeriveActivityReservedFieldsNullInV1(t *testing.T) {
	a := DeriveActivity(&Worker{ObservedContainerState: "Running", RunningTaskCount: intPtr(1)})
	if a.CurrentTaskUid != "" || a.CurrentEventId != "" {
		t.Fatalf("v1 must leave currentTaskUid/currentEventId empty, got %q/%q", a.CurrentTaskUid, a.CurrentEventId)
	}
}
