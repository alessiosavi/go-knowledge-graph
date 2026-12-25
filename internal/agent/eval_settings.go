package agent

import (
	"github.com/alessiosavi/go-knowledge-graph/internal/config"
	"github.com/alessiosavi/go-knowledge-graph/internal/embed"
	"github.com/alessiosavi/go-knowledge-graph/internal/settings"
)

// EvalSettings holds the shared settings projections that describe the answer engine.
type EvalSettings struct {
	Agent, ProductTextSearch, Embedder map[string]any
}

func ProjectEvalSettings(cfg config.Config) EvalSettings {
	agentBase, agentModel := ResolveEndpoint(cfg.Agent)
	embedderModel := embed.ResolveModel(cfg.Embedder.Provider, cfg.Embedder.Model)
	return EvalSettings{
		Agent: map[string]any{
			"auth": cfg.Agent.Auth, "base_url": settings.RedactURL(agentBase), "model": agentModel,
			"temperature": cfg.Agent.Temperature, "max_tokens": cfg.Agent.MaxTokens, "reasoning_efforts": cfg.Agent.ReasoningEfforts,
			"stream": cfg.Agent.Stream, "max_steps": cfg.Agent.MaxSteps, "timeout_s": cfg.Agent.TimeoutS,
			"context_budget_kb": cfg.Agent.ContextBudgetKB, "top_k_enabled": cfg.Agent.TopKEnabled,
			"compact_tokens": cfg.Agent.CompactTokens, "context_window_tokens": cfg.Agent.ContextWindowTokens,
			"search_products":      cfg.Agent.SearchProductSlots(),
			"answer_max_products":  cfg.Agent.AnswerProductLimit(),
			"max_calls_per_step":   cfg.Agent.ToolCallLimit(),
			"parallel_tools":       cfg.Agent.ToolConcurrency(),
			"system_prompt_sha256": settings.SHA256([]byte(EffectiveSystemPrompt(cfg))),
		},
		ProductTextSearch: map[string]any{
			"enabled": cfg.ProductText.Search, "floor": cfg.ProductText.Floor,
			"search_timeout": cfg.ProductText.SearchTimeout, "auto_timeout": cfg.ProductText.AutoTimeout,
		},
		Embedder: map[string]any{
			"enabled": cfg.Embedder.Enabled, "provider": cfg.Embedder.Provider,
			"base_url": settings.RedactURL(cfg.Embedder.BaseURL), "model": embedderModel, "dim": cfg.Embedder.Dim,
			"query_furl": settings.RedactURL(cfg.Embedder.QueryFURL), "product_furl": settings.RedactURL(cfg.Embedder.ProductFURL),
			"batch_size": cfg.Embedder.BatchSize,
		},
	}
}
