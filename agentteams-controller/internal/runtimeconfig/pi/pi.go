// Package pi exposes the Pi harness configuration surface.
package pi

import "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/runtimeconfig"

// Adapter is the compiled Pi harness surface adapter.
type Adapter struct{}

// New builds the adapter.
func New() *Adapter { return &Adapter{} }

// Surface implements runtimeconfig.Adapter.
//
// SurfaceVersion "2026-12-12" is v3 of the headless configuration plane and
// declares ONLY the keys the managed Pi worker image actually consumes:
//
//   - model.model   -> desired.model.model
//   - model.baseUrl -> desired.model.gatewayUrl
//
// The Pi entrypoint resolves those two keys from the controller-projected
// runtime.yaml at container start (scripts/runtime_env.py desired_model) and
// writes the pi models.json provider binding plus the agent default model; the
// Matrix bridge then launches one long-lived
//
//	pi --mode rpc --provider agentteams-gateway --model <id> --no-approve
//
// process per room (design 03-harness-pi §5.1; --no-approve is a constant per
// design D8 because RPC mode has no per-call tool approval). Nothing in the
// image reads runtime.configDir / runtime.permissionMode / runtime.maxSteps /
// plugins.dir / plugins.packages / mcp.servers / sessions.retentionDays, and
// the image does not re-materialise the projection per turn, so every declared
// field applies at container restart and the write plane reports pendingRestart.
//
// v2 (2026-12-11) additionally declared those unconsumed keys; they produced
// editable controls that silently did nothing, so they are removed. Existing
// documents keep whatever they already store.
func (*Adapter) Surface() runtimeconfig.Surface {
	return runtimeconfig.Surface{
		Runtime:        "pi",
		RuntimeVersion: "0.1",
		// v4 (2026-12-12): model binding belongs to the Worker model field
		// (model config card / PUT /workers/{name}); the Pi entrypoint
		// materialises it into models.json during container start. Runtime-
		// native options (packages/extensions) are managed by their own
		// channels, so this surface carries no fields until they are wired.
		SurfaceVersion: "2026-12-12-v4",
		Faces:          []runtimeconfig.Face{},
	}
}
