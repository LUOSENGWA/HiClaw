// Package deepseek exposes the DeepSeek Harness configuration surface.
package deepseek

import "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/runtimeconfig"

// Adapter is the compiled DeepSeek Harness surface adapter.
type Adapter struct{}

// New builds the adapter.
func New() *Adapter { return &Adapter{} }

// Surface implements runtimeconfig.Adapter.
//
// SurfaceVersion "2026-12-12" is v3 of the headless configuration plane and
// declares ONLY the keys the managed DSH worker image actually consumes:
//
//   - model.model   -> desired.model.model
//   - model.baseUrl -> desired.model.gatewayUrl
//
// Both are read by the worker image (scripts/runtime_env.py) from the
// controller-projected runtime.yaml. The worker mirrors that object from
// shared storage ONCE, in its entrypoint (mc mirror of agents/<worker>/runtime/),
// and the Matrix bridge then re-reads the LOCAL file per turn — so a
// controller write only reaches the running worker after the container is
// restarted. Every field therefore declares Applies: restart, and the write
// plane reports the written keys as pendingRestart.
//
// v2 (2026-12-11) additionally declared model.provider, runtime.profile,
// runtime.permissionMode, runtime.maxTokens, plugins.profileDir,
// plugins.packages, mcp.servers and sessions.retentionDays. None of them is
// read by the worker image: model.provider is fixed by the gateway route,
// the DSH profile patch layer hard-codes llm maxTokens (16384), the profile
// plugin channel owns plugins.*, the adapter wires exactly one hard-coded
// stdio TeamHarness MCP server (desired.mcpServers is never read), and
// permission mode is a container-env lever (DSH_PERMISSION_MODE, re-applied
// by the adapter runner every turn), not a runtime.yaml field. Declaring
// them produced editable controls that silently did nothing, so they are
// removed; the values already stored in existing documents are left
// untouched.
func (*Adapter) Surface() runtimeconfig.Surface {
	return runtimeconfig.Surface{
		Runtime:        "deepseek-harness",
		RuntimeVersion: "0.1",
		// v5 (2026-12-12): the first runtime-native face. The prompt overlay is
		// read from desired.inlineConfig by the adapter context (context.js) and
		// rendered by the reconcile from the Worker spec identity/soul/agents, so
		// the write path mirrors the values onto the Worker (member_config.go) and
		// the next reconcile keeps them. runtime.yaml is materialised only at
		// container start, hence applies=restart for every field. The model
		// binding stays the Worker model field (v4 decision).
		SurfaceVersion: "2026-12-12-v5",
		Faces: []runtimeconfig.Face{
			{ID: "prompt", Label: "Prompt", Fields: []runtimeconfig.Field{
				{Key: KeyPromptIdentity, Type: "string", Applies: runtimeconfig.AppliesRestart, Class: runtimeconfig.ClassDefinition},
				{Key: KeyPromptSoul, Type: "string", Applies: runtimeconfig.AppliesRestart, Class: runtimeconfig.ClassDefinition},
				{Key: KeyPromptAgents, Type: "string", Applies: runtimeconfig.AppliesRestart, Class: runtimeconfig.ClassDefinition},
			}},
		},
	}
}
