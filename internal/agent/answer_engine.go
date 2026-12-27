package agent

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"slices"

	"github.com/alessiosavi/go-knowledge-graph/internal/buildinfo"
	"github.com/alessiosavi/go-knowledge-graph/internal/config"
	"github.com/alessiosavi/go-knowledge-graph/internal/obs"
	"github.com/alessiosavi/go-knowledge-graph/internal/settings"
	"github.com/alessiosavi/go-knowledge-graph/internal/vocabulary"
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
		Version       int // Raise it when the server's own answer rules change, such as which cards it shows or what a search lists.
		PromptsSHA256 string
		ToolsSHA256   string
		Settings      EvalSettings
		Reads         map[string]any
	}{3, engine.PromptsSHA256, engine.ToolsSHA256, ProjectEvalSettings(cfg), engineReads(cfg)})
	if err == nil {
		engine.Digest = settings.SHA256(payload)
	}
	return engine
}

// engineReads holds the switches outside the shared settings projection that
// change which evidence a run can read or how it is shown.
func engineReads(cfg config.Config) map[string]any {
	return map[string]any{
		"ask_view": cfg.Agent.AskView, "max_tool_calls": cfg.Agent.ResponseToolCallLimit(),
		"read_timeout_ms": cfg.Limits.ReadTimeout().Milliseconds(), "facts": cfg.Facts,
		"chunk_vectors": cfg.ChunkVectors.Reads(), "chunk_vector_domains": slices.Sorted(slices.Values(cfg.ChunkVectors.Domains)),
		"vocabulary": stagedVocabularies(cfg.Vocabulary.Dir),
	}
}

// stagedVocabularies fingerprints the files that startup loads. Whether their
// evidence still holds depends on the graph and is reported by the agent status.
func stagedVocabularies(dir string) map[string]string {
	if dir == "" {
		return nil
	}
	source := vocabulary.FileSource(dir)
	domains, err := source.Domains()
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return map[string]string{"": "unreadable"}
	}
	files := make(map[string]string, len(domains))
	for _, domain := range domains {
		_, raw, _ := source.Load(context.Background(), domain) // Startup reports invalid files.
		files[domain] = settings.SHA256(raw)
	}
	return files
}
