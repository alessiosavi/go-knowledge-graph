package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"

	"github.com/alessiosavi/go-knowledge-graph/internal/agent"
	"github.com/alessiosavi/go-knowledge-graph/internal/config"
	"github.com/alessiosavi/go-knowledge-graph/internal/judge"
	"github.com/alessiosavi/go-knowledge-graph/internal/search"
	"github.com/alessiosavi/go-knowledge-graph/internal/settings"
)

// Eval commands run without judge workers, regardless of the loaded mode.
const evalJudgeMode = "off"

// Version 2 binds structured evaluations to the Responses contract.
const evalSettingsVersion = 2

func runEvalSettings(args []string, stdout, stderr io.Writer) int {
	const usage = "usage: gkg eval-settings"
	fs := flag.NewFlagSet("eval-settings", flag.ContinueOnError)
	fs.SetOutput(stderr)
	// Route help and usage errors to their respective streams after parsing.
	fs.Usage = func() {}
	err := fs.Parse(args)
	if errors.Is(err, flag.ErrHelp) {
		fmt.Fprintln(stdout, usage)
		return 0
	}
	if err != nil || fs.NArg() != 0 {
		fmt.Fprintln(stderr, usage)
		return 2
	}
	cfg, err := loadConfig()
	if err != nil {
		// Config parser errors can quote input values.
		fmt.Fprintln(stderr, "gkg eval-settings: could not load configuration")
		return 1
	}
	projection := evalSettingsProjection(cfg)
	hash, err := hashEvalSettingsProjection(projection)
	if err != nil {
		fmt.Fprintln(stderr, "gkg eval-settings: could not encode projection")
		return 1
	}
	overrides := map[string]any{
		"judge":    map[string]any{"mode": evalJudgeMode},
		"memgraph": map[string]any{"uri": settings.RedactURL(cfg.Memgraph.URI)},
		"server": map[string]any{
			"addr": cfg.Server.Addr, "pprof_addr": cfg.Server.PprofAddr, "api_key": settings.Secret(cfg.Server.APIKey),
		},
	}
	asserted := map[string]any{
		"judge": map[string]any{
			"mode": cfg.Judge.Mode, "store_inputs": cfg.Judge.StoreInputs,
			"verify_floor": cfg.Judge.VerifyFloor, "sample_pct": cfg.Judge.SamplePct,
		},
		"facts": map[string]any{
			"require_confirmation": cfg.Facts.RequireConfirmation, "allow_unverified_reads": cfg.Facts.AllowUnverifiedReads,
		},
		"ingest": map[string]any{"store_floor": cfg.Ingest.StoreFloor, "assert_floor": cfg.Ingest.AssertFloor},
		"agent":  map[string]any{"enabled": cfg.Agent.Enabled},
	}
	enc := json.NewEncoder(stdout)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(map[string]any{
		"projection": projection, "overrides": overrides, "asserted": asserted, "hash": hash,
		"engine": agent.EngineForConfig(cfg),
	}); err != nil {
		fmt.Fprintln(stderr, "gkg eval-settings: could not write settings")
		return 1
	}
	return 0
}

func evalSettingsProjection(cfg config.Config) map[string]any {
	return evalSettingsProjectionWithAgent(cfg, agent.ProjectEvalSettings(cfg))
}

func evalSettingsProjectionWithAgent(cfg config.Config, projected agent.EvalSettings) map[string]any {
	judgeBase, judgeModel := judge.ResolveEndpoint(cfg.Judge)
	return map[string]any{
		"version":       evalSettingsVersion,
		"leg_overrides": search.EvalLegSettings(nil),
		"judge": map[string]any{
			"auth": cfg.Judge.Auth, "base_url": settings.RedactURL(judgeBase), "model": judgeModel,
			"temperature": cfg.Judge.Temperature, "max_tokens": cfg.Judge.MaxTokens, "reasoning_effort": cfg.Judge.ReasoningEffort,
			"prompt_version": judge.PromptVersion, "prompt_sha256": settings.SHA256([]byte(judge.Prompt())),
		},
		"agent": projected.Agent,
		"gcp": map[string]any{
			"credentials": cfg.GCP.Credentials,
			"route":       map[string]any{"host": cfg.GCP.Route.Host, "project": cfg.GCP.Route.Project, "location": cfg.GCP.Route.Location},
		},
		"embedder": projected.Embedder,
		"limits": map[string]any{
			"cypher_rows": cfg.Limits.CypherRows, "cypher_timeout_ms": cfg.Limits.CypherTimeoutMS, "read_timeout_ms": cfg.Limits.ReadTimeoutMS,
		},
	}
}

func hashEvalSettingsProjection(projection map[string]any) (string, error) {
	var data bytes.Buffer
	enc := json.NewEncoder(&data)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(projection); err != nil {
		return "", err
	}
	return settings.SHA256(bytes.TrimSuffix(data.Bytes(), []byte("\n"))), nil
}
