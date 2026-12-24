package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"time"

	"github.com/alessiosavi/go-knowledge-graph/internal/agent"
	"github.com/alessiosavi/go-knowledge-graph/internal/config"
	"github.com/alessiosavi/go-knowledge-graph/internal/evalgate"
	"github.com/alessiosavi/go-knowledge-graph/internal/reteval"
	"github.com/alessiosavi/go-knowledge-graph/internal/search"
)

func boundEvalAgentSettings(cfg config.Config, opt evalAgentOptions, questions []evalAgentQuestion, manifest *reteval.Manifest) (string, error) {
	settings := evalSettingsProjection(cfg)
	settings["route"] = opt.route
	today := "request"
	if opt.today != nil {
		today = opt.today.Format(time.DateOnly)
	}
	settings["today"] = today
	settings["provider_arm"] = opt.providerArm
	settings["exact_scope"] = opt.exactScope || opt.route == evalAskRoute
	settings["leg_overrides"] = search.EvalLegSettings(opt.legs)
	settings["valid_rows"] = manifest
	settings["facts"] = cfg.Facts
	settings["product_text_search"] = map[string]any{
		"enabled": cfg.ProductText.Search, "floor": cfg.ProductText.Floor,
		"search_timeout": cfg.ProductText.SearchTimeout, "auto_timeout": cfg.ProductText.AutoTimeout,
	}
	askView := cfg.Agent.AskView && (opt.route == evalAskRoute || slices.ContainsFunc(questions, func(q evalAgentQuestion) bool {
		return slices.Contains(q.routes, evalAskRoute)
	}))
	if askView {
		settings["ask_view"] = "structured"
		delete(settings["agent"].(map[string]any), "system_prompt_sha256")
	}
	if opt.route == evalResponsesRoute {
		settings["responses_contract"] = evalResponsesContract
	}
	if opt.route == evalResponsesRoute || askView {
		settings["responses_prompts"] = agent.EvalResponsePrompts(cfg)
		settings["responses_total_tool_limit"] = cfg.Agent.ResponseToolCallLimit()
	}
	type request struct {
		ID     string
		Ask    agent.AskRequest
		SSE    bool
		Answer []byte
		Turns  []string `json:"turns,omitempty"`
		Routes []string `json:"routes,omitempty"`
	}
	requests := make([]request, 0, len(questions))
	for _, q := range questions {
		if len(q.turns) != 0 {
			profile := opt.historyProfile
			if profile == "" {
				profile = evalgate.HistoryCommerce
			}
			settings["history_profile"] = profile
		}
		requests = append(requests, request{ID: q.id, Ask: q.ask, SSE: q.sse, Answer: q.answer, Turns: q.turns, Routes: q.routes})
	}
	settings["selected_requests"] = requests
	return hashEvalSettingsProjection(settings)
}

func loadEvalValidSubset(path string) ([]string, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var subset []string
	if err := json.Unmarshal(raw, &subset); err != nil {
		return nil, fmt.Errorf("read valid subset: %w", err)
	}
	if len(subset) == 0 {
		return nil, errors.New("valid subset must contain at least one row ID")
	}
	return subset, nil
}

func selectEvalValidRows(questions []evalAgentQuestion, m reteval.Manifest, subset []string) ([]evalAgentQuestion, error) {
	valid := make(map[string]reteval.ManifestRow, len(m.Rows))
	for _, row := range m.Rows {
		valid[row.ID] = row
	}
	expected := valid
	if subset != nil {
		expected = make(map[string]reteval.ManifestRow, len(subset))
		for _, id := range subset {
			row, ok := valid[id]
			if _, duplicate := expected[id]; !ok || duplicate {
				return nil, fmt.Errorf("valid subset contains an unknown or duplicate row ID %q", id)
			}
			expected[id] = row
		}
	}
	if len(expected) == 0 {
		return nil, errors.New("answer evaluation requires at least one valid manifest row")
	}
	selected := make([]evalAgentQuestion, 0, len(expected))
	for _, q := range questions {
		row, ok := expected[q.id]
		if !ok {
			continue
		}
		if row.Question == "" {
			return nil, fmt.Errorf("valid row %q is missing frozen question metadata; rerun eval-retrieval validate", q.id)
		}
		var request struct {
			Input  string `json:"input"`
			Domain string `json:"domain"`
		}
		if err := json.Unmarshal(q.answer, &request); err != nil {
			return nil, fmt.Errorf("verify answer row %q: %w", q.id, err)
		}
		if request.Input != row.Question {
			return nil, fmt.Errorf("answer row %q question differs from frozen gold", q.id)
		}
		if request.Domain != row.Domain {
			return nil, fmt.Errorf("answer row %q domain differs from frozen gold", q.id)
		}
		delete(expected, q.id)
		selected = append(selected, q)
	}
	for _, row := range m.Rows {
		if _, missing := expected[row.ID]; missing {
			return nil, fmt.Errorf("missing answer question for expected manifest row %q", row.ID)
		}
	}
	return selected, nil
}
