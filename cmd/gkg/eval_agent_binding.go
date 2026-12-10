package main

import (
	"encoding/json"
	"errors"

	"github.com/alessiosavi/go-knowledge-graph/internal/agent"
	"github.com/alessiosavi/go-knowledge-graph/internal/config"
	"github.com/alessiosavi/go-knowledge-graph/internal/reteval"
)

func boundEvalAgentSettings(cfg config.Config, opt evalAgentOptions, questions []evalAgentQuestion, manifest *reteval.Manifest) (string, error) {
	settings := evalSettingsProjection(cfg)
	settings["route"] = opt.route
	settings["provider_arm"] = opt.providerArm
	settings["exact_scope"] = opt.exactScope || opt.route == evalAskRoute
	settings["leg_overrides"] = opt.legs
	settings["valid_rows"] = manifest
	settings["facts"] = cfg.Facts
	settings["product_text_search"] = map[string]any{
		"enabled": cfg.ProductText.Search, "floor": cfg.ProductText.Floor,
		"search_timeout": cfg.ProductText.SearchTimeout, "auto_timeout": cfg.ProductText.AutoTimeout,
	}
	if opt.route == evalAnswerRoute {
		system, final := agent.EvalAnswerPrompts(cfg)
		settings["answer_system_prompt"] = settingsSHA256([]byte(system))
		settings["answer_final_prompt"] = settingsSHA256([]byte(final))
	}
	type request struct {
		ID     string
		Ask    agent.AskRequest
		SSE    bool
		Answer json.RawMessage
	}
	requests := make([]request, 0, len(questions))
	for _, q := range questions {
		requests = append(requests, request{ID: q.id, Ask: q.ask, SSE: q.sse, Answer: q.answer})
	}
	settings["selected_requests"] = requests
	return hashEvalSettingsProjection(settings)
}

func selectEvalValidRows(questions []evalAgentQuestion, m reteval.Manifest) ([]evalAgentQuestion, error) {
	valid := make(map[string]bool, len(m.Rows))
	for _, row := range m.Rows {
		valid[row.ID] = true
	}
	selected := make([]evalAgentQuestion, 0, len(questions))
	for _, q := range questions {
		if !valid[q.id] {
			continue
		}
		// If validation applied a domain override, answer requests must
		// use it too so that both evaluators read the same corpus.
		if m.Domain != "" {
			var payload map[string]json.RawMessage
			if err := json.Unmarshal(q.answer, &payload); err != nil {
				return nil, err
			}
			domain, err := json.Marshal(m.Domain)
			if err != nil {
				return nil, err
			}
			payload["domain"] = domain
			q.answer, err = json.Marshal(payload)
			if err != nil {
				return nil, err
			}
		}
		selected = append(selected, q)
	}
	if len(selected) == 0 {
		return nil, errors.New("no selected answer questions are in the valid-row manifest")
	}
	return selected, nil
}
