package agent

import (
	"encoding/json"

	"github.com/alessiosavi/go-knowledge-graph/internal/buildinfo"
	"github.com/alessiosavi/go-knowledge-graph/internal/config"
	"github.com/alessiosavi/go-knowledge-graph/internal/obs"
	"github.com/alessiosavi/go-knowledge-graph/internal/settings"
)

// EngineForConfig fingerprints the two prompt and tool surfaces separately,
// then binds those fingerprints to the shared, redacted answer settings.
func EngineForConfig(cfg config.Config) obs.AgentEngine {
	prompts, _ := json.Marshal(struct {
		Text      string
		Responses map[string]EvalResponsePrompt
	}{EffectiveSystemPrompt(cfg), EvalResponsePrompts(cfg)})
	// Fingerprint the emitted JSON in plain Ask then structured order.
	tools, _ := json.Marshal([2]json.RawMessage{modelTools[false], modelTools[true]})
	engine := obs.AgentEngine{
		Build: buildinfo.Commit(), ProviderModel: "unknown",
		PromptsSHA256: settings.SHA256(prompts), ToolsSHA256: settings.SHA256(tools),
	}
	payload, err := json.Marshal(struct {
		Version       int
		PromptsSHA256 string
		ToolsSHA256   string
		Settings      EvalSettings
	}{1, engine.PromptsSHA256, engine.ToolsSHA256, ProjectEvalSettings(cfg)})
	if err == nil {
		engine.Digest = settings.SHA256(payload)
	}
	return engine
}
