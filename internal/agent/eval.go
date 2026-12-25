package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"time"

	"github.com/alessiosavi/go-knowledge-graph/internal/config"
	"github.com/alessiosavi/go-knowledge-graph/internal/graph"
	"github.com/alessiosavi/go-knowledge-graph/internal/llmauth"
	"github.com/alessiosavi/go-knowledge-graph/internal/obs"
	"github.com/alessiosavi/go-knowledge-graph/internal/search"
)

// EvalOption configures an agent used by the offline evaluation runner.
type EvalOption func(*Server)

type evalExactScopeKey struct{}

// WithEvalExactScope keeps an evaluation in the requested domain, even if it
// has linked subdomains. The scope policy is local to the eval runner.
func WithEvalExactScope(ctx context.Context) context.Context {
	return context.WithValue(ctx, evalExactScopeKey{}, struct{}{})
}

type evalSearchLegsKey struct{}

// WithEvalSearchLegOverrides passes request-local read settings to search.
func WithEvalSearchLegOverrides(ctx context.Context, overrides map[string]bool) context.Context {
	if len(overrides) == 0 {
		return ctx
	}
	return context.WithValue(ctx, evalSearchLegsKey{}, search.WithEvalLegOverrides(overrides))
}

func evalSearchOptions(ctx context.Context, opts []search.Option) []search.Option {
	if override, ok := ctx.Value(evalSearchLegsKey{}).(search.Option); ok {
		opts = append(opts, override)
	}
	if o := evalObservation(ctx); o != nil {
		legs := map[string]int{}
		o.SearchLegs = append(o.SearchLegs, legs)
		opts = append(opts, search.ObserveLegs(func(leg string, hits int) { legs[leg] = hits }))
	}
	return opts
}

// NewEvalServer builds the same ask agent with evaluation-only options.
func NewEvalServer(cfg config.Config, store *graph.Store, emb search.QueryEmbedder, options ...EvalOption) *Server {
	return NewEvalServerWithEngine(cfg, store, emb, EngineForConfig(cfg), options...)
}

// NewEvalServerWithEngine reuses the invocation's fingerprint when isolating
// stream negotiation state in a fresh server.
func NewEvalServerWithEngine(cfg config.Config, store *graph.Store, emb search.QueryEmbedder, engine obs.AgentEngine, options ...EvalOption) *Server {
	s := newServer(cfg, store, emb, engine)
	for _, opt := range options {
		opt(s)
	}
	return s
}

// WithEvalStore injects a simulated graph for offline evaluation tests.
func WithEvalStore(store graphStore) EvalOption {
	return func(s *Server) { s.store = store }
}

// WithEvalVocabulary shares the startup snapshot across eval servers in a run.
func WithEvalVocabulary(startup VocabularyStartup) EvalOption {
	return func(s *Server) { s.SetVocabulary(startup) }
}

// WithEvalToday fixes the prompt date for every request through this eval server.
func WithEvalToday(today time.Time) EvalOption {
	return func(s *Server) { s.clock = func() time.Time { return today } }
}

// WithEvalTransport meters provider attempts and checks for a ledger stop
// before the agent turns a refused send into a retry or fallback. Redirects
// are disabled so a provider cannot send a request outside the metered host.
func WithEvalTransport(transport http.RoundTripper, gate func() error) EvalOption {
	return func(s *Server) {
		s.llm.http.Transport = transport
		s.llm.http.CheckRedirect = llmauth.RejectRedirect
		s.llm.attemptGate = gate
	}
}

// WithEvalTokenProvider supplies a scripted credential for provider tests.
func WithEvalTokenProvider(tokens llmauth.TokenProvider) EvalOption {
	return func(s *Server) { s.llm.tokens = tokens }
}

// EvalEndpoint returns the effective model and host for ledger validation.
func EvalEndpoint(cfg config.AgentConfig) (model, host string, err error) {
	base, model := ResolveEndpoint(cfg)
	u, err := url.Parse(base)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" ||
		u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return "", "", errors.New("invalid agent base URL")
	}
	return model, u.Host, nil
}

// NormalizeEvalAsk uses the JSON endpoint's request validation before the
// runner sends any ask from the frozen input.
func NormalizeEvalAsk(cfg config.AgentConfig, req AskRequest) (AskRequest, error) {
	_, model := ResolveEndpoint(cfg)
	return normalizeAskQuestion(req, configuredGeneration(cfg, model))
}

// EvalStreamMemoEmpty reports whether neither streaming fallback is memoized.
func (s *Server) EvalStreamMemoEmpty() bool {
	unsupported, contentOnly := s.llm.streamState()
	return !unsupported && !contentOnly
}

// EvalEvidence records the capped text sent to the model and classifies the
// full tool result without retaining that result.
type EvalEvidence struct {
	Tool      string          `json:"tool"`
	Arguments json.RawMessage `json:"arguments"`
	Visible   string          `json:"visible"`
	Error     bool            `json:"error"`
}

// EvalObservation collects data for one eval request. Read it after the request finishes.
type EvalObservation struct {
	Counts                obs.AgentCounts
	ProviderModel         string
	Evidence              []EvalEvidence
	ToolErrors            int
	UnknownTools          int
	DiscardedExtraContent int
	Steps                 int
	Err                   error
	Unanswered            string // Why a text ask replied with a stock sentence: no_answer or final_turn_failed.
	AnswerText            string // Final reply before citation markers are removed, for answer mode only.
	SearchLegs            []map[string]int
}

type evalObservationKey struct{}

// WithEvalObservation installs the observer for one in-process eval request.
func WithEvalObservation(ctx context.Context, o *EvalObservation) context.Context {
	return context.WithValue(ctx, evalObservationKey{}, o)
}

func evalObservation(ctx context.Context) *EvalObservation {
	o, _ := ctx.Value(evalObservationKey{}).(*EvalObservation)
	return o
}

func (s *Server) observeEvalEvidence(ctx context.Context, item EvidenceItem, visible string) {
	o := evalObservation(ctx)
	if o == nil {
		return
	}
	var result map[string]json.RawMessage
	_ = json.Unmarshal(item.Result, &result)
	_, failed := result["error"]
	o.Evidence = append(o.Evidence, EvalEvidence{Tool: item.Tool, Arguments: item.Arguments, Visible: visible, Error: failed})
	if failed {
		o.ToolErrors++
	}
	if s.toolRunner(item.Tool) == nil {
		o.UnknownTools++
	}
}

// EvalErrorClass preserves the evaluation vocabulary across plain and SSE asks.
func EvalErrorClass(err error) (class string, permanent bool) {
	if err == nil {
		return "", false
	}
	if auth := llmauth.Class(err); auth != "" {
		return "auth", auth == llmauth.PermanentClass
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "timeout", false
	}
	var provider *providerError
	var rejection *generationRejection
	if errors.As(err, &rejection) {
		provider = rejection.providerError
	} else if !errors.As(err, &provider) {
		return "other", false
	}
	switch {
	case provider.status == 0:
		return "unreachable", false
	case provider.status == http.StatusUnauthorized || provider.status == http.StatusForbidden:
		// A rejected static credential invalidates the arm instead of scoring as model failures.
		return "auth", true
	case provider.status == http.StatusTooManyRequests:
		return "rate_limited", false
	case provider.status >= 500 && provider.status < 600:
		return "provider_5xx", false
	case provider.status >= 400 && provider.status < 500:
		return "provider_4xx", false
	default:
		return "other", false
	}
}

type EvalResponsePrompt struct {
	System, User           string
	FinalSystem, FinalUser string
}

// EvalResponsePrompts binds eval resumes to reference framing and answer policy.
func EvalResponsePrompts(cfg config.Config) map[string]EvalResponsePrompt {
	reference := responsePromptReference{context: &AnswerContext{
		ProductIDs: []string{"shop.example:fixture"},
		History:    []HistoryTurn{{Role: "user", Text: "Compare \"the first one\".\nUse the manual."}},
	}}
	in := responsePromptInput{
		input: "What fits?", reference: reference,
		maxProducts: cfg.Agent.AnswerProductLimit(), callLimit: cfg.Agent.ToolCallLimit(),
	}
	variants := map[string]EvalResponsePrompt{
		"event": {System: fmt.Sprintf(responseEventRule, "0001-01-01")},
	}
	for _, variant := range []struct {
		name         string
		mode         instructionsMode
		instructions string
	}{
		{name: "default"},
		{name: "append", mode: instructionsAppend, instructions: "Omit prices."},
		{name: "replace", mode: instructionsReplace, instructions: "Return JSON with one product title."},
	} {
		in.mode, in.instructions = variant.mode, variant.instructions
		// Only the offline fixture uses a fixed nonce. Live prompts use a random nonce.
		prompt := renderResponsePrompts(context.Background(), cfg, in, "0000000000000000")
		variants[variant.name] = EvalResponsePrompt{
			System: prompt.messages[0].Content, User: prompt.messages[1].Content,
			FinalSystem: prompt.finalSystem, FinalUser: prompt.messages[1].Content,
		}
	}
	return variants
}
