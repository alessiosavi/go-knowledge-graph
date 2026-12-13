package obs

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"net/url"
	"strings"
	"time"

	"github.com/alessiosavi/GoGPUtils/redact"
	"github.com/alessiosavi/go-knowledge-graph/internal/config"
	"github.com/alessiosavi/go-knowledge-graph/internal/llmauth"
)

const AgentAskIDHeader = "X-Gkg-Ask-Id"

// ErrAgentClientWrite identifies failure to deliver an SSE response to the client.
var ErrAgentClientWrite = errors.New("agent client write failed")

const (
	AgentRouteAsk       = "ask"
	AgentRouteAskStream = "ask_stream"
	AgentRouteAnswer    = "answer"
	AgentRouteResponses = "responses"
	AgentRouteMCPAsk    = "mcp_ask"

	RefusedStepCap        = "step_cap"
	RefusedResponseCap    = "response_cap"
	RefusedContextBudget  = "context_budget"
	RefusedToolNotAllowed = "tool_not_allowed"
)

type agentAskKey struct{}

// AgentAskLog records one ask. The request owner serializes updates and
// finishes the record after the last tool call.
type AgentAskLog struct {
	ID               string
	logger           *slog.Logger
	full             bool
	start            time.Time
	route, model     string
	question, domain string
	answer, outcome  string
	steps, calls     int
	refused          map[string]int
	stepBudget       bool
	contextBudget    bool
	redact           func(string) string
	credentials      []string
	authorizations   map[string]struct{}
}

func StartAgentAsk(ctx context.Context, cfg config.Config, route string) (context.Context, *AgentAskLog) {
	l := &AgentAskLog{ID: newAgentID("ask_")}
	if logger := slog.Default(); cfg.Agent.Log != config.AgentLogOff && logger.Enabled(ctx, slog.LevelInfo) {
		l.logger, l.full = logger, cfg.Agent.Log == config.AgentLogFull
		l.start, l.route, l.model = time.Now(), route, cfg.Agent.Model
		if l.model == "" {
			l.model = config.DefaultAgentModel
		}
		l.refused = make(map[string]int)
		l.credentials = configuredAgentLogCredentials(cfg)
		l.redact = agentLogRedactor(l.credentials...)
	}
	return context.WithValue(ctx, agentAskKey{}, l), l
}

func newAgentID(prefix string) string {
	var random [12]byte
	rand.Read(random[:])
	return prefix + hex.EncodeToString(random[:])
}

func NewConversationID() string { return newAgentID("conv_") }

// Conversation attaches the Responses identity to this ask's log lines.
func (l *AgentAskLog) Conversation(id, previousID string, caller ResponsePrincipal) {
	if l.enabled() {
		l.logger = l.logger.With("conversation_id", id, "previous_response_id", previousID,
			"caller", l.redact(caller.Name), "caller_source", string(caller.Source))
	}
}

// ProductEvidence records the decision without logging the user's history
// or the model's draft. Respect the same logging policy as the ask.
func (l *AgentAskLog) ProductEvidence(reply, proposal, incomplete bool, opened, direct, candidates, accepted int) {
	if l.enabled() {
		l.logger.Info("product evidence", "ask_id", l.ID, "clarification_reply", reply, "private_proposal", proposal, "incomplete", incomplete, "opened", opened, "direct", direct, "candidates", candidates, "accepted", accepted)
	}
}

func AgentAsk(ctx context.Context) *AgentAskLog {
	l, _ := ctx.Value(agentAskKey{}).(*AgentAskLog)
	return l
}

func (l *AgentAskLog) enabled() bool { return l != nil && l.logger != nil }

func configuredAgentLogCredentials(cfg config.Config) []string {
	secrets := []string{
		cfg.Server.APIKey, cfg.Server.EdgeAssertionKey, cfg.Agent.APIKey, cfg.Memgraph.Password,
		cfg.Extractor.OpenAI.APIKey, cfg.Embedder.APIKey, cfg.Converter.APIKey, cfg.Judge.APIKey,
	}
	for _, endpoint := range []string{
		cfg.Memgraph.URI, cfg.Agent.BaseURL, cfg.Judge.BaseURL, cfg.Extractor.OpenAI.BaseURL,
		cfg.Extractor.Sidecar.URL, cfg.Embedder.BaseURL, cfg.Embedder.QueryFURL,
		cfg.Embedder.ProductFURL, cfg.Converter.URL,
	} {
		u, _ := url.Parse(endpoint)
		secrets = appendURLCredentials(secrets, u)
	}
	proxy, _ := cfg.Ingest.FetchProxyURL()
	return appendURLCredentials(secrets, proxy)
}

func appendURLCredentials(secrets []string, u *url.URL) []string {
	if u == nil {
		return secrets
	}
	if u.User != nil {
		user := u.User.Username()
		password, hasPassword := u.User.Password()
		switch {
		case hasPassword && password != "":
			// A username next to a password is an identity, not a secret:
			// masking it would hide ordinary words such as the default "gkg".
			basic := base64.StdEncoding.EncodeToString([]byte(user + ":" + password))
			secrets = append(secrets, password, user+":"+password, u.User.String(), basic)
		case user != "":
			// A username without a password is the credential (token as user).
			secrets = append(secrets, user, u.User.String())
		}
	}
	for name, values := range u.Query() {
		if strings.EqualFold(name, "key") || redact.IsSecretKey(name) {
			secrets = append(secrets, values...)
		}
	}
	return secrets
}

// agentLogRedactor also recognizes patterns escaped inside logged JSON text.
func agentLogRedactor(secrets ...string) func(string) string {
	patterns := append([]string(nil), secrets...)
	for _, secret := range secrets {
		encoded, _ := json.Marshal(secret)
		if escaped := string(encoded[1 : len(encoded)-1]); escaped != secret {
			patterns = append(patterns, escaped)
		}
	}
	return llmauth.SecretRedactor(patterns...)
}

func (l *AgentAskLog) RememberAuthorization(value string) {
	if !l.enabled() {
		return
	}
	if _, seen := l.authorizations[value]; seen {
		return
	}
	if l.authorizations == nil {
		l.authorizations = make(map[string]struct{})
	}
	l.authorizations[value] = struct{}{}
	l.credentials = append(l.credentials, llmauth.AuthorizationSecrets(value)...)
	l.redact = agentLogRedactor(l.credentials...)
}

// Instructions attaches the caller instruction metadata to ask logs.
func (l *AgentAskLog) Instructions(mode, instructions string) {
	if !l.enabled() || instructions == "" {
		return
	}
	digest := sha256.Sum256([]byte(instructions))
	l.logger = l.logger.With("instructions_mode", mode, "instructions_sha256", hex.EncodeToString(digest[:]),
		"instructions_bytes", len(instructions))
}

func (l *AgentAskLog) Question(question, domain string) {
	if l.enabled() {
		l.question, l.domain = question, domain
	}
}

// NextStep counts tool-requesting model turns, including a fallback plan.
// A zero limit leaves the budget state alone for calls on a tools-less turn.
func (l *AgentAskLog) NextStep(maxSteps int) int {
	if !l.enabled() {
		return 0
	}
	l.steps++
	if maxSteps > 0 {
		l.stepBudget = l.steps >= maxSteps
	}
	return l.steps
}

func (l *AgentAskLog) ReachContextBudget() {
	if l.enabled() {
		l.contextBudget = true
	}
}

// CompactionWindow logs a summarizer turn under its continuation's ask ID.
func (l *AgentAskLog) CompactionWindow(ctx context.Context, window int, duration time.Duration, summary string, err error) {
	if !l.enabled() {
		return
	}
	attrs := []slog.Attr{
		slog.String("ask_id", l.ID),
		slog.String("route", l.route),
		slog.Int("window", window),
		slog.Int64("duration_ms", duration.Milliseconds()),
		slog.String("outcome", ToolOutcome(err)),
	}
	if l.full && err == nil {
		attrs = append(attrs, slog.String("summary", l.redact(summary)))
	}
	l.logger.LogAttrs(ctx, slog.LevelInfo, "agent compaction window", attrs...)
}

type AgentToolCall struct {
	Step, Call      int
	Tool, Arguments string
	Duration        time.Duration
	Err             error
	Refused         string
	ResultBytes     int
	Truncated       bool
	Result          []byte              // Unclipped text for full logging.
	CapResult       func(string) string // Applied after redacting the whole result.
}

func (l *AgentAskLog) ToolCall(ctx context.Context, call AgentToolCall) {
	if !l.enabled() {
		return
	}
	l.calls++
	if call.Refused != "" {
		l.refused[call.Refused]++
	}
	attrs := []slog.Attr{
		slog.String("ask_id", l.ID),
		slog.String("route", l.route),
		slog.Int("step", call.Step),
		slog.Int("call", call.Call),
		slog.String("tool", l.redact(call.Tool)),
		slog.String("arguments", l.redact(call.Arguments)),
		slog.Int64("duration_ms", call.Duration.Milliseconds()),
		slog.String("outcome", ToolOutcome(call.Err)),
		slog.String("refused", call.Refused),
		slog.Int("result_bytes", call.ResultBytes),
		slog.Bool("transcript_truncated", call.Truncated),
	}
	if call.Err != nil {
		attrs = append(attrs, slog.String("error", l.redact(call.Err.Error())))
	}
	if l.full {
		result := l.redact(string(call.Result))
		if call.CapResult != nil {
			result = call.CapResult(result)
		}
		attrs = append(attrs, slog.String("result", result))
	}
	l.logger.LogAttrs(ctx, slog.LevelInfo, "agent tool call", attrs...)
}

func (l *AgentAskLog) Answer(text, outcome string) {
	if l.enabled() {
		l.answer, l.outcome = text, outcome
	}
}

// UseAskerResult supplies the public result when an Asker did not record a
// raw model reply through the agent loop.
func (l *AgentAskLog) UseAskerResult(text string, steps int) {
	if !l.enabled() || l.outcome != "" {
		return
	}
	l.steps = max(l.steps, steps)
	l.answer, l.outcome = text, "answered"
	if strings.TrimSpace(text) == "" {
		l.outcome = "no_answer"
	}
}

func (l *AgentAskLog) Finish(ctx context.Context, err error) {
	if !l.enabled() {
		return
	}
	// An SSE handler can return before its worker logs the failed delivery.
	// The request context may be canceled by then as part of normal HTTP cleanup.
	clientWriteError := errors.Is(err, ErrAgentClientWrite)
	if err != nil && !clientWriteError && ctx.Err() != nil {
		err = ctx.Err()
	}
	outcome := l.outcome
	switch {
	case clientWriteError:
		outcome = "client_write_error"
	case errors.Is(err, context.DeadlineExceeded):
		outcome = "timeout"
	case errors.Is(err, context.Canceled):
		outcome = "canceled"
	case err != nil:
		outcome = "error"
	case outcome == "":
		outcome = "no_answer"
	}
	l.logger.InfoContext(ctx, "agent ask",
		"ask_id", l.ID,
		"route", l.route,
		"domain", l.redact(l.domain),
		"model", l.redact(l.model),
		"question", l.redact(l.question),
		"answer", l.redact(l.answer),
		"steps", l.steps,
		"tool_calls", l.calls,
		"refused_step_cap", l.refused[RefusedStepCap],
		"refused_response_cap", l.refused[RefusedResponseCap],
		"refused_context_budget", l.refused[RefusedContextBudget],
		"refused_tool_not_allowed", l.refused[RefusedToolNotAllowed],
		"step_budget_reached", l.stepBudget,
		"context_budget_reached", l.contextBudget,
		"outcome", outcome,
		"duration_ms", time.Since(l.start).Milliseconds())
}
