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
	"regexp"
	"strings"
	"time"

	"github.com/alessiosavi/GoGPUtils/redact"
	"github.com/alessiosavi/go-knowledge-graph/internal/config"
	"github.com/alessiosavi/go-knowledge-graph/internal/llmauth"
)

const AgentAskIDHeader = "X-Gkg-Ask-Id"

// ErrAgentClientWrite identifies failure to deliver a response to the client.
var ErrAgentClientWrite = errors.New("agent client write failed")

const (
	AgentRouteAsk       = "ask"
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

	kind, failureClass, delivery  string
	httpStatus                    int
	suppliedHistory, replayed     int
	historySHA256                 string
	contextProducts               []string
	cards, alternatives, warnings []string
	droppedMarkers                int
	usage                         agentAskUsage
	term                          *AgentTerm
	engine                        AgentEngine
	counts                        AgentCounts
}

type AgentTerm struct {
	TermID, ReadingID, Outcome, PickSource, Query, Reason string
	EligibleIDs, InjectedIDs                              []string
}

func (l *AgentAskLog) Term(term AgentTerm) {
	if l.Enabled() {
		l.term = &term
	}
}

type agentAskUsage struct {
	Prompt     int  `json:"prompt"`
	Completion int  `json:"completion"`
	Total      int  `json:"total"`
	Estimated  bool `json:"estimated"`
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
	if l.Enabled() {
		l.logger = l.logger.With("conversation_id", id, "previous_response_id", previousID,
			"caller", l.summaryString(caller.Name), "caller_source", string(caller.Source))
	}
}

func AgentAsk(ctx context.Context) *AgentAskLog {
	l, _ := ctx.Value(agentAskKey{}).(*AgentAskLog)
	return l
}

func (l *AgentAskLog) Enabled() bool { return l != nil && l.logger != nil }

func (l *AgentAskLog) Kind(kind string) {
	if l.Enabled() {
		l.kind = kind
	}
}

func (l *AgentAskLog) HTTP(status int, failureClass string) {
	if l.Enabled() {
		l.httpStatus, l.failureClass = status, failureClass
	}
}

func (l *AgentAskLog) Delivery(delivery string) {
	if l.Enabled() {
		l.delivery = delivery
	}
}

func (l *AgentAskLog) History(supplied, replayed int, sha256 string) {
	if l.Enabled() {
		l.suppliedHistory, l.replayed, l.historySHA256 = supplied, replayed, sha256
	}
}

func (l *AgentAskLog) ContextProducts(ids []string) {
	if l.Enabled() {
		l.contextProducts = ids
	}
}

func (l *AgentAskLog) Projection(cards, alternatives []string, droppedMarkers int, warnings []string) {
	if l.Enabled() {
		l.cards, l.alternatives, l.droppedMarkers, l.warnings = cards, alternatives, droppedMarkers, warnings
	}
}

func (l *AgentAskLog) Usage(prompt, completion, total int, estimated bool) {
	if l.Enabled() {
		l.usage = agentAskUsage{Prompt: prompt, Completion: completion, Total: total, Estimated: estimated}
	}
}

const agentSummaryURLBoundary = `\s\p{Z}<>"'` + "`" + `“”‘’)\[\]`

// Match URL text up to Markdown and prose delimiters, allowing a bracketed host.
var agentSummaryURL = regexp.MustCompile(`[a-zA-Z][a-zA-Z0-9+.-]*://` +
	`(?:(?:[^/?#@` + agentSummaryURLBoundary + `]*@)?\[[^` + agentSummaryURLBoundary + `]+\])?` +
	`[^` + agentSummaryURLBoundary + `]*`)

func isAgentURLCredential(name string) bool {
	return strings.EqualFold(name, "key") || redact.IsSecretKey(name)
}

// The shared redactor handles URL syntax. Also apply the configured credential
// detector to query keys and inspect URL-valued parameters one level deep.
func redactAgentSummaryURL(value string, inspectNested bool) string {
	safe := redact.URL(value)
	head, _, _ := strings.Cut(safe, "#")
	base, query, hasQuery := strings.Cut(head, "?")
	if !hasQuery {
		return safe
	}
	pairs := strings.Split(query, "&")
	for i, pair := range pairs {
		name, rawValue, assigned := strings.Cut(pair, "=")
		if !assigned {
			continue
		}
		key, err := url.QueryUnescape(name)
		if err == nil && isAgentURLCredential(key) {
			pairs[i] = name + "=" + redact.Marker
			continue
		}
		if inspectNested {
			decoded, err := url.QueryUnescape(rawValue)
			if err != nil {
				decoded = rawValue
			}
			if match := agentSummaryURL.FindStringIndex(decoded); match != nil && match[0] == 0 {
				if nested := redactAgentSummaryURL(decoded, false); nested != decoded {
					pairs[i] = name + "=" + url.QueryEscape(nested)
				}
			}
		}
	}
	return base + "?" + strings.Join(pairs, "&") + safe[len(head):]
}

func (l *AgentAskLog) summaryString(value string) string {
	if strings.Contains(value, "://") {
		value = agentSummaryURL.ReplaceAllStringFunc(value, func(raw string) string {
			return redactAgentSummaryURL(raw, true)
		})
	}
	return l.redact(value)
}

var agentSummaryProductID = regexp.MustCompile(`^(?:[0-9a-f]{32}|[a-z0-9][a-z0-9.-]*\.[a-z]{2,}:[A-Za-z0-9._-]{1,128})$`)

func (l *AgentAskLog) summaryID(value string) string {
	if !agentSummaryProductID.MatchString(value) {
		return "[redacted-id]"
	}
	return l.redact(value)
}

func summaryStrings(values []string, summarize func(string) string) []string {
	out := make([]string, len(values))
	for i, value := range values {
		out[i] = summarize(value)
	}
	return out
}

// AgentCredentialRedactor masks configured credentials in provider metadata.
func AgentCredentialRedactor(cfg config.Config) func(string) string {
	return agentLogRedactor(configuredAgentLogCredentials(cfg)...)
}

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
		if isAgentURLCredential(name) {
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
	if !l.Enabled() {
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
	if !l.Enabled() || instructions == "" {
		return
	}
	digest := sha256.Sum256([]byte(instructions))
	l.logger = l.logger.With("instructions_mode", mode, "instructions_sha256", hex.EncodeToString(digest[:]),
		"instructions_bytes", len(instructions))
}

func (l *AgentAskLog) Question(question, domain string) {
	if l.Enabled() {
		l.question, l.domain = question, domain
	}
}

// NextStep counts tool-requesting model turns, including a fallback plan.
// A zero limit leaves the budget state alone for calls on a tools-less turn.
func (l *AgentAskLog) NextStep(maxSteps int) int {
	if !l.Enabled() {
		return 0
	}
	l.steps++
	if maxSteps > 0 {
		l.stepBudget = l.steps >= maxSteps
	}
	return l.steps
}

func (l *AgentAskLog) ReachContextBudget() {
	if l.Enabled() {
		l.contextBudget = true
	}
}

// CompactionWindow logs a summarizer turn under its continuation's ask ID.
func (l *AgentAskLog) CompactionWindow(ctx context.Context, window int, duration time.Duration, summary string, err error) {
	if !l.Enabled() {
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
	if !l.Enabled() {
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
	if l.Enabled() {
		l.answer, l.outcome = text, outcome
	}
}

// UseAskerResult supplies the public result when an Asker did not record a
// raw model reply through the agent loop.
func (l *AgentAskLog) UseAskerResult(text string, steps int) {
	if !l.Enabled() || l.outcome != "" {
		return
	}
	l.steps = max(l.steps, steps)
	l.answer, l.outcome = text, "answered"
	if strings.TrimSpace(text) == "" {
		l.outcome = "no_answer"
	}
}

func (l *AgentAskLog) Finish(ctx context.Context, err error) {
	if !l.Enabled() {
		return
	}
	// A stream handler can return before its worker logs the failed delivery.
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
	fields := []any{
		"ask_id", l.ID,
		"route", l.route,
		"domain", l.summaryString(l.domain),
		"model", l.summaryString(l.model),
		"question", l.summaryString(l.question),
		"answer", l.summaryString(l.answer),
		"steps", l.steps,
		"tool_calls", l.calls,
		"refused_step_cap", l.refused[RefusedStepCap],
		"refused_response_cap", l.refused[RefusedResponseCap],
		"refused_context_budget", l.refused[RefusedContextBudget],
		"refused_tool_not_allowed", l.refused[RefusedToolNotAllowed],
		"step_budget_reached", l.stepBudget,
		"context_budget_reached", l.contextBudget,
		"outcome", outcome,
		"kind", l.kind,
		"http_status", l.httpStatus,
		"failure_class", l.summaryString(l.failureClass),
		"delivery", l.delivery,
		"supplied_history_turns", l.suppliedHistory,
		"replayed_turns", l.replayed,
		"history_sha256", l.historySHA256,
		"context_product_ids", summaryStrings(l.contextProducts, l.summaryID),
		"cards", summaryStrings(l.cards, l.summaryID),
		"alternatives", summaryStrings(l.alternatives, l.summaryID),
		"dropped_markers", l.droppedMarkers,
		"warnings", summaryStrings(l.warnings, l.summaryString),
		"usage", l.usage,
		"duration_ms", time.Since(l.start).Milliseconds(),
	}
	if l.engine.Build != "" {
		fields = append(fields, "engine", l.engine.Digest, "build", l.engine.Build,
			"prompts_sha256", l.engine.PromptsSHA256, "tools_sha256", l.engine.ToolsSHA256,
			"provider_model", l.engine.ProviderModel, "counts", l.counts)
	}
	if term := l.term; term != nil {
		fields = append(fields,
			"term_id", l.summaryString(term.TermID), "reading_id", l.summaryString(term.ReadingID),
			"term_outcome", term.Outcome, "pick_source", term.PickSource,
			"query", l.summaryString(term.Query), "eligible_ids", summaryStrings(term.EligibleIDs, l.summaryID),
			"injected_ids", summaryStrings(term.InjectedIDs, l.summaryID), "reason", term.Reason)
	}
	l.logger.InfoContext(ctx, "agent ask", fields...)
}
