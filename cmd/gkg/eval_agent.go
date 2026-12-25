package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/alessiosavi/go-knowledge-graph/internal/agent"
	"github.com/alessiosavi/go-knowledge-graph/internal/api"
	"github.com/alessiosavi/go-knowledge-graph/internal/config"
	"github.com/alessiosavi/go-knowledge-graph/internal/embed"
	"github.com/alessiosavi/go-knowledge-graph/internal/evalgate"
	"github.com/alessiosavi/go-knowledge-graph/internal/graph"
	"github.com/alessiosavi/go-knowledge-graph/internal/llmusage"
	"github.com/alessiosavi/go-knowledge-graph/internal/obs"
	"github.com/alessiosavi/go-knowledge-graph/internal/reteval"
	"github.com/alessiosavi/go-knowledge-graph/internal/search"
)

type evalAgentOptions struct {
	questions, out, arm, family, manifest, ledger, genesis, runID, allotment, only string
	route, providerArm, snapshotID, settingsHash, validRows, validSubset           string
	engineDigest                                                                   string
	historyProfile                                                                 string
	stopFile, embedLedger, embedCap, embedPrice                                    string
	today                                                                          *time.Time
	bindInvocation                                                                 bool
	exactScope                                                                     bool
	legs                                                                           map[string]bool
}

const (
	evalAskRoute          = evalgate.AskRoute
	evalResponsesRoute    = evalgate.ResponsesRoute
	evalResponsesContract = "gkg-answer/2"
	evalAskPath           = "/v1/agent/ask"
)

type evalAgentQuestion struct {
	id       string
	route    string
	ask      agent.AskRequest
	sse      bool
	answer   []byte
	turns    []string
	routes   []string
	progress evalAgentChainProgress
}

type evalAgentMetadata struct {
	ID           string          `json:"id"`
	Arm          string          `json:"arm"`
	Model        string          `json:"model"`
	Manifest     string          `json:"manifest"`
	SnapshotID   string          `json:"snapshot_id,omitempty"`
	SettingsHash string          `json:"settings_hash,omitempty"`
	RunID        string          `json:"run_id,omitempty"`
	Engine       obs.AgentEngine `json:"engine"`
	Counts       obs.AgentCounts `json:"counts"`
}

func (m *evalAgentMetadata) recordTelemetry(o agent.EvalObservation) {
	m.Counts = o.Counts
	if m.Counts.FirstSearch == "" {
		m.Counts.FirstSearch = "none"
	}
	if o.ProviderModel != "" {
		m.Engine.ProviderModel = o.ProviderModel
	}
}

type evalAgentAnswer struct {
	evalAgentMetadata
	*evalEmbeddingCounts
	Answer                string               `json:"answer"`
	Steps                 int                  `json:"steps"`
	LatencyMS             int64                `json:"latency_ms"`
	ErrorClass            *string              `json:"error_class"`
	Evidence              []agent.EvalEvidence `json:"evidence"`
	ToolErrors            int                  `json:"tool_errors"`
	UnknownTools          int                  `json:"unknown_tools"`
	Calls                 []llmusage.Call      `json:"calls"`
	SSE                   *evalAgentSSE        `json:"sse"`
	DiscardedExtraContent int                  `json:"discarded_extra_content"`
	SearchLegs            []map[string]int     `json:"search_legs,omitempty"`
}

type evalAgentStructuredAnswer struct {
	evalAgentMetadata
	*evalEmbeddingCounts
	Route            string               `json:"route"`
	HTTPStatus       int                  `json:"http_status"`
	Response         json.RawMessage      `json:"response"`
	PreCleaningReply string               `json:"pre_cleaning_reply"`
	VisibleEvidence  []agent.EvalEvidence `json:"visible_evidence"`
	MS               int64                `json:"ms"`
	ErrorClass       string               `json:"error_class,omitempty"`
	ResponseText     string               `json:"response_text,omitempty"`
	Calls            []llmusage.Call      `json:"calls"`
	SearchLegs       []map[string]int     `json:"search_legs"`

	*evalgate.ChainTurn
}

type evalAgentSSE struct {
	Tool  int    `json:"tool"`
	Delta int    `json:"delta"`
	Done  int    `json:"done"`
	Error int    `json:"error"`
	Last  string `json:"last"`
}

func runEvalAgent(args []string, stderr io.Writer) int {
	fs := flag.NewFlagSet("eval-agent", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {
		fmt.Fprintln(stderr, "usage: gkg eval-agent --questions A.jsonl --out answers.jsonl --arm DS|GM --manifest SHA --ledger L --ledger-genesis SHA --run-id R --allotment USD [--route ask|responses] [--snapshot ID] [--provider-arm DS|GM]")
		fmt.Fprintln(stderr, "The default route is ask. The structured responses route requires --snapshot.")
		fmt.Fprintln(stderr, "Question rows with turns require --route responses.")
		fmt.Fprintln(stderr, "For streaming text answers, use an ask question row with sse set to true.")
		fs.PrintDefaults()
	}
	var opt evalAgentOptions
	fs.StringVar(&opt.questions, "questions", "", "frozen question JSONL")
	fs.StringVar(&opt.out, "out", "", "resumable answer JSONL")
	fs.StringVar(&opt.arm, "arm", "", "evaluation arm name (DS and GM also select their ledger provider)")
	fs.StringVar(&opt.providerArm, "provider-arm", "", "ledger arm (DS or GM) for a named evaluation arm")
	fs.StringVar(&opt.snapshotID, "snapshot", "", "frozen snapshot identifier")
	fs.StringVar(&opt.validRows, "valid-rows", "", "require and verify the answer questions in this retrieval manifest")
	fs.StringVar(&opt.validSubset, "valid-subset", "", "frozen JSON array of row IDs from --valid-rows")
	fs.BoolVar(&opt.exactScope, "exact-scope", false, "restrict structured answer routes to the exact domain")
	evalLegFlags(fs, &opt.legs)
	fs.StringVar(&opt.family, "family", "A", "ledger family (A for agent, S for smoke, probe or warm-up)")
	fs.StringVar(&opt.manifest, "manifest", "", "frozen manifest SHA")
	fs.StringVar(&opt.ledger, "ledger", "", "existing provider ledger")
	fs.StringVar(&opt.genesis, "ledger-genesis", "", "SHA-256 of the ledger header line")
	fs.StringVar(&opt.runID, "run-id", "", "invocation ID for ledger accounting and chained output")
	fs.StringVar(&opt.allotment, "allotment", "", "run allotment in USD")
	fs.StringVar(&opt.only, "only", "", "comma-separated frozen question row IDs")
	fs.StringVar(&opt.route, "route", evalAskRoute, "agent route (ask or responses)")
	fs.Func("today", "fixed UTC prompt date (YYYY-MM-DD) for the run", func(raw string) error {
		today, err := time.Parse(time.DateOnly, raw)
		if err != nil {
			return err
		}
		opt.today = &today
		return nil
	})
	fs.StringVar(&opt.historyProfile, "history-profile", evalgate.HistoryCommerce, "history profile for chained responses (webui or commerce)")
	fs.StringVar(&opt.stopFile, "stop-file", "", "stop on the first provider rate limit and write a JSON marker here")
	fs.StringVar(&opt.embedLedger, "embed-ledger", "", "existing shared query-embedding reservation and status JSONL")
	fs.StringVar(&opt.embedCap, "embed-cap", "", "cumulative query-embedding cap in USD, including reservations from earlier runs")
	fs.StringVar(&opt.embedPrice, "embed-price", "", "query-embedding USD per million estimated tokens (upper bound: one token per byte)")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	var emptyStopFlag, emptyEmbeddingFlag bool
	fs.Visit(func(f *flag.Flag) {
		if f.Value.String() == "" {
			emptyStopFlag = emptyStopFlag || f.Name == "stop-file"
			emptyEmbeddingFlag = emptyEmbeddingFlag || strings.HasPrefix(f.Name, "embed-")
		}
	})
	if emptyStopFlag {
		fmt.Fprintln(stderr, "gkg eval-agent: --stop-file requires a nonempty value")
		return 2
	}
	if code := opt.checkStopFile(stderr); code != 0 {
		return code
	}
	if emptyEmbeddingFlag {
		fmt.Fprintln(stderr, "gkg eval-agent: embedding safety flags require nonempty values")
		return 2
	}
	if err := opt.validateEmbeddingFlags(); err != nil {
		fmt.Fprintf(stderr, "gkg eval-agent: %v\n", err)
		return 2
	}
	if opt.route == "answer" {
		fmt.Fprintln(stderr, "gkg eval-agent: --route answer was retired; use --route responses")
		return 2
	}
	if fs.NArg() != 0 || opt.questions == "" || opt.out == "" || opt.arm == "" || opt.route == "" ||
		opt.manifest == "" || opt.ledger == "" || opt.genesis == "" || opt.runID == "" || opt.allotment == "" {
		fs.Usage()
		return 2
	}
	cfg, err := loadConfig()
	if err != nil {
		fmt.Fprintf(stderr, "gkg eval-agent: %v\n", err)
		return 2
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return runEvalAgentRun(ctx, opt, cfg, stderr)
}

func (opt evalAgentOptions) validateEmbeddingFlags() error {
	if (opt.embedLedger != "" || opt.embedCap != "" || opt.embedPrice != "") &&
		(opt.embedLedger == "" || opt.embedCap == "" || opt.embedPrice == "") {
		return errors.New("--embed-ledger, --embed-cap and --embed-price must be supplied together")
	}
	return nil
}

func runEvalAgentRun(ctx context.Context, opt evalAgentOptions, cfg config.Config, stderr io.Writer, options ...agent.EvalOption) int {
	openGraph := func(ctx context.Context, emb search.QueryEmbedder) (*graph.Store, func(), error) {
		st, err := graph.Open(ctx, cfg)
		if err != nil {
			return nil, nil, err
		}
		closeGraph := func() { st.Close(context.Background()) }
		// The normal read path avoids recording an embedding-space marker.
		if _, err := prepareChunkVectors(ctx, st, cfg, emb, nil, opt.legs["chunk_dense"], nil); err != nil {
			closeGraph()
			return nil, nil, err
		}
		// Serve preloads this index too: without it the first question can lose
		// its title hits. Unguarded runs keep their start as it was.
		if opt.stopFile != "" || opt.embedLedger != "" {
			if err := st.WarmProductLinks(ctx); err != nil {
				closeGraph()
				return nil, nil, err
			}
		}
		return st, closeGraph, nil
	}
	return runEvalAgentWithGraph(ctx, opt, cfg, stderr, openGraph, options...)
}

func runEvalAgentWithGraph(ctx context.Context, opt evalAgentOptions, cfg config.Config, stderr io.Writer,
	openGraph func(context.Context, search.QueryEmbedder) (*graph.Store, func(), error), options ...agent.EvalOption) int {
	if code := opt.checkStopFile(stderr); code != 0 {
		return code
	}
	report := func(err error, code int) int {
		fmt.Fprintf(stderr, "gkg eval-agent: %v\n", err)
		return code
	}
	fail := func(err error) int {
		var rateLimit *llmusage.RateLimitStop
		if errors.As(err, &rateLimit) {
			if writeErr := llmusage.WriteEvalStopFile(opt.stopFile, opt.runID, rateLimit); writeErr != nil {
				fmt.Fprintf(stderr, "gkg eval-agent: write stop file: %v\n", writeErr)
			}
			return report(err, 5)
		}
		if errors.Is(err, llmusage.ErrLedgerStop) {
			return report(err, 4)
		}
		return report(err, 2)
	}
	if err := opt.validateEmbeddingFlags(); err != nil {
		return fail(err)
	}
	switch opt.route {
	case "":
		opt.route = evalAskRoute
	case evalAskRoute, evalResponsesRoute:
	default:
		return fail(errors.New("route must be ask or responses"))
	}
	switch opt.historyProfile {
	case "":
		opt.historyProfile = evalgate.HistoryCommerce
	case evalgate.HistoryWebUI, evalgate.HistoryCommerce:
	default:
		return fail(errors.New("history profile must be webui or commerce"))
	}
	if opt.today != nil && opt.route == evalAskRoute && !cfg.Agent.AskView {
		return fail(errors.New("--today with --route ask needs GKG_AGENT_ASK_VIEW=true: the old text prompts carry no date"))
	}
	if opt.family != "A" && opt.family != "S" {
		return fail(errors.New("family must be A or S"))
	}
	if opt.providerArm == "" {
		opt.providerArm = opt.arm
	}
	if (opt.arm == "DS" || opt.arm == "GM") && opt.providerArm != opt.arm {
		return fail(errors.New("DS and GM arm names must use their matching ledger arm"))
	}
	if (opt.providerArm != "DS" || cfg.Agent.Auth != config.AuthStatic) && (opt.providerArm != "GM" || cfg.Agent.Auth != config.AuthGCP) {
		return fail(errors.New("ledger arm must match the configured agent auth (DS=static, GM=gcp)"))
	}
	if !cfg.Agent.Enabled {
		return fail(errors.New("agent is not enabled (agent.enabled=false)"))
	}
	structured := opt.route != evalAskRoute
	if structured && !cfg.Agent.AnswerEnabled {
		return fail(errors.New("structured answers are not enabled (agent.answer_enabled=false)"))
	}
	model, host, err := agent.EvalEndpoint(cfg.Agent)
	if err != nil {
		return fail(err)
	}
	if strings.TrimSpace(opt.arm) == "" {
		return fail(errors.New("arm name is required"))
	}
	if (structured || len(opt.legs) != 0 || opt.arm != opt.providerArm) && strings.TrimSpace(opt.snapshotID) == "" {
		return fail(errors.New("--snapshot is required for structured answer routes, named arms and read overrides"))
	}
	if opt.validRows != "" && !structured {
		return fail(errors.New("--valid-rows requires --route responses"))
	}
	if opt.validSubset != "" && opt.validRows == "" {
		return fail(errors.New("--valid-subset requires --valid-rows"))
	}
	questions, err := readEvalAgentQuestions(opt, cfg.Agent)
	if err != nil {
		return fail(fmt.Errorf("read frozen questions: %w", err))
	}

	if opt.exactScope || opt.route == evalAskRoute {
		ctx = agent.WithEvalExactScope(ctx)
	}
	ctx = agent.WithEvalSearchLegOverrides(ctx, opt.legs)
	var validManifest *reteval.Manifest
	if opt.validRows != "" {
		m, err := reteval.LoadManifest(opt.validRows)
		if err != nil {
			return fail(err)
		}
		if m.SnapshotID != opt.snapshotID || m.ExactScope != opt.exactScope {
			return fail(errors.New("valid-row manifest snapshot or scope mismatch"))
		}
		validManifest = &m
		var subset []string
		if opt.validSubset != "" {
			subset, err = loadEvalValidSubset(opt.validSubset)
			if err != nil {
				return fail(err)
			}
		}
		questions, err = selectEvalValidRows(questions, m, subset)
		if err != nil {
			return fail(err)
		}
	}
	opt.bindInvocation = slices.ContainsFunc(questions, func(q evalAgentQuestion) bool { return len(q.turns) != 0 })
	if opt.snapshotID != "" || opt.today != nil || (opt.route == evalAskRoute && cfg.Agent.AskView) {
		opt.settingsHash, err = boundEvalAgentSettings(cfg, opt, questions, validManifest)
		if err != nil {
			return fail(err)
		}
	}

	engine := agent.EngineForConfig(cfg)
	if engine.Digest == "" {
		return fail(errors.New("could not encode answer engine settings"))
	}
	opt.engineDigest = engine.Digest

	// Require the ledger to exist before creating an answer file that could
	// otherwise also create the ledger (for example through a dangling symlink).
	ledgerInfo, err := os.Stat(opt.ledger)
	if err != nil {
		return fail(fmt.Errorf("stat ledger: %w", err))
	}
	ledgerFiles := []os.FileInfo{ledgerInfo}
	if opt.embedLedger != "" {
		info, err := os.Stat(opt.embedLedger)
		if err != nil {
			return fail(fmt.Errorf("stat embedding ledger: %w", err))
		}
		ledgerFiles = append(ledgerFiles, info)
	}
	out, done, err := openEvalAgentResume(opt, model, ledgerFiles...)
	if err != nil {
		return fail(fmt.Errorf("resume answers: %w", err))
	}
	if out == nil {
		out, err = createEvalOutput(opt.out)
		if err != nil {
			return fail(fmt.Errorf("create answers: %w", err))
		}
	}
	defer out.Close()
	var embeddingTransport http.RoundTripper
	safety := opt.stopFile != "" || opt.embedLedger != ""
	if safety {
		outInfo, err := out.Stat()
		if err != nil {
			return fail(err)
		}
		t, err := llmusage.OpenEmbeddingTransport(ctx, opt.embedLedger, opt.embedCap, opt.embedPrice, opt.runID, opt.stopFile != "", outInfo, ledgerInfo)
		if err != nil {
			return fail(err)
		}
		defer t.Close()
		embeddingTransport = t
		ctx = search.WithEvalQueryEmbeddingJoin(context.WithValue(ctx, evalEmbeddingTelemetryKey{}, true))
		// An output or ledger alias can have created the marker path.
		if code := llmusage.CheckEvalStopFile(opt.stopFile, "gkg eval-agent", stderr); code != 0 {
			return code
		}
	}
	pending := questions[:0]
	for _, q := range questions {
		if len(q.turns) != 0 {
			q.progress, err = resumeEvalAgentChain(q, done, opt.historyProfile)
			if err != nil {
				return fail(err)
			}
			if q.progress.next == len(q.turns) {
				continue
			}
		} else if saved, answered := done[q.id]; answered {
			if saved != nil {
				return fail(fmt.Errorf("saved row %q is a turn but the frozen question is not a chain", q.id))
			}
			continue
		}
		pending = append(pending, q)
	}
	ledger, err := llmusage.OpenContext(ctx, llmusage.Run{
		Path: opt.ledger, Genesis: opt.genesis, Provider: opt.providerArm, Model: model, RunID: opt.runID,
		Family: opt.family, Manifest: opt.manifest, AllotmentUSD: opt.allotment,
	})
	if err != nil {
		return fail(err)
	}
	defer ledger.Close()
	// Close only after every selected question or turn has a durable answer row.
	complete := func() int {
		if err := out.Sync(); err != nil {
			return fail(fmt.Errorf("sync answers: %w", err))
		}
		if err := ledger.CompleteContext(ctx); err != nil {
			return fail(err)
		}
		return 0
	}
	if len(pending) == 0 {
		return complete()
	}
	var emb search.QueryEmbedder
	if cfg.Embedder.Enabled {
		provider, err := embed.FromConfigWithQueryTransport(cfg, embeddingTransport)
		if err != nil {
			return fail(err)
		}
		emb = provider
		if embeddingTransport != nil {
			emb = evalAgentEmbedder{provider}
		}
	}
	st, closeGraph, err := openGraph(ctx, emb)
	if err != nil {
		return fail(err)
	}
	defer closeGraph()
	transport, err := llmusage.NewTransport(ledger, host, llmusage.AskIDKey)
	if err != nil {
		return fail(err)
	}
	defer transport.CloseIdleConnections()
	if opt.stopFile != "" {
		transport.StopOnRateLimit()
	}
	options = append(options, agent.WithEvalTransport(transport, ledger.Check))
	if opt.today != nil {
		options = append(options, agent.WithEvalToday(*opt.today))
	}
	if st != nil {
		vocab := agent.LoadVocabulary(ctx, cfg.Vocabulary, st, st)
		options = append(options, agent.WithEvalVocabulary(vocab))
	}
	newServer := func() *agent.Server { return agent.NewEvalServerWithEngine(cfg, st, emb, engine, options...) }
	var plain *agent.Server
	enc := json.NewEncoder(out)
	for _, q := range pending {
		if err := ledger.Check(); err != nil {
			if evalAgentInterrupted(err, safety) {
				return fail(err)
			}
			return report(err, 4)
		}
		if err := ctx.Err(); err != nil {
			return fail(err)
		}
		var server *agent.Server
		if q.sse {
			server = newServer()
			if !server.EvalStreamMemoEmpty() {
				return fail(errors.New("fresh agent has a populated stream memo"))
			}
		} else {
			if plain == nil {
				plain = newServer()
			}
			server = plain
		}
		metadata := evalAgentMetadata{ID: q.id, Arm: opt.arm, Model: model, Manifest: opt.manifest,
			SnapshotID: opt.snapshotID, SettingsHash: opt.settingsHash, Engine: engine}
		if opt.bindInvocation {
			metadata.RunID = opt.runID
		}
		if len(q.turns) != 0 {
			stopCode := 2
			check := func() error {
				if err := ledger.Check(); err != nil {
					stopCode = 4
					return err
				}
				return ctx.Err()
			}
			appendRow := func(row evalAgentStructuredAnswer) error {
				return appendEvalAgentAttempt(out, enc, row, nil)
			}
			if err := runEvalAgentChain(ctx, evalAgentChainHandler(server, q), transport, q, metadata, opt.historyProfile, check, appendRow, safety); err != nil {
				if stopped := ledger.Check(); evalAgentInterrupted(stopped, safety) {
					return fail(stopped)
				}
				return report(err, stopCode)
			}
			continue
		}
		var row any
		var answerErr error
		var stopAfterAppend bool
		var finished bool
		if structured {
			answer, err := evalAgentAnswerRow(ctx, server.ResponsesHandler(), transport, q, metadata)
			row, answerErr = answer, err
			finished = answer.ErrorClass == ""
		} else {
			answer, permanent := evalAgentAskRow(ctx, server, transport, q, metadata, cfg.Agent.AskView)
			row, stopAfterAppend = answer, permanent
			finished = answer.ErrorClass == nil
		}
		if err := ledger.Check(); evalAgentInterrupted(err, safety) {
			return fail(err)
		}
		if err := ctx.Err(); !finished && evalAgentInterrupted(err, safety) {
			return fail(err)
		}
		stopCode := 2
		if err := appendEvalAgentAttempt(out, enc, row, func() error {
			err := ledger.Check()
			if err != nil {
				stopCode = 4
			}
			return err
		}); err != nil {
			return report(err, stopCode)
		}
		if answerErr != nil {
			return fail(answerErr)
		}
		if err := ctx.Err(); err != nil {
			return fail(err)
		}
		if stopAfterAppend {
			return fail(errors.New("agent provider stopped on permanent authentication failure"))
		}
	}
	return complete()
}

func appendEvalAgentAttempt(out *os.File, enc *json.Encoder, row any, after func() error) error {
	if err := enc.Encode(row); err != nil {
		return fmt.Errorf("append answer: %w", err)
	}
	if err := out.Sync(); err != nil {
		return fmt.Errorf("sync answer: %w", err)
	}
	if after != nil {
		return after()
	}
	return nil
}

func withEvalAgentRequest(ctx context.Context, id string, observation *agent.EvalObservation) context.Context {
	return agent.WithEvalObservation(llmusage.WithID(ctx, id), observation)
}

func evalAgentAskRow(ctx context.Context, server *agent.Server, transport *llmusage.Transport, q evalAgentQuestion, metadata evalAgentMetadata, view bool) (evalAgentAnswer, bool) {
	row := evalAgentAnswer{evalAgentMetadata: metadata}
	ctx, stats := withEvalEmbeddingStats(ctx)
	started := time.Now()
	var observation agent.EvalObservation
	var response agent.AskResponse
	var askErr error
	if q.sse {
		row.SSE = new(evalAgentSSE)
		response, observation, askErr = askEvalAgentStream(ctx, server, q, row.SSE)
		if askErr != nil && row.SSE.Last == "" {
			// A preflight failure can return HTTP 502 before any event.
			row.SSE.Error, row.SSE.Last = 1, "error"
		}
	} else {
		askCtx := withEvalAgentRequest(ctx, q.id, &observation)
		response, askErr = server.Ask(askCtx, q.ask)
	}
	row.evalEmbeddingCounts = stats.counts()
	row.LatencyMS = time.Since(started).Milliseconds()
	row.Calls = transport.TakeCalls(q.id)
	row.recordTelemetry(observation)
	row.Evidence = observation.Evidence
	if row.Evidence == nil {
		row.Evidence = []agent.EvalEvidence{}
	}
	row.Steps = observation.Steps
	if view {
		row.SearchLegs = observation.SearchLegs
	}
	row.ToolErrors, row.UnknownTools = observation.ToolErrors, observation.UnknownTools
	row.DiscardedExtraContent = observation.DiscardedExtraContent
	class, permanent := agent.EvalErrorClass(askErr)
	if class == "" {
		class = observation.Unanswered
	}
	if class != "" {
		row.ErrorClass = &class
	} else {
		row.Answer = response.Answer
	}
	return row, permanent
}

func evalAgentAnswerRow(ctx context.Context, handler http.Handler, transport *llmusage.Transport, q evalAgentQuestion, metadata evalAgentMetadata) (evalAgentStructuredAnswer, error) {
	started := time.Now()
	var observation agent.EvalObservation
	ctx, stats := withEvalEmbeddingStats(ctx)
	ctx = withEvalAgentRequest(ctx, q.id, &observation)
	route, path := evalResponsesRoute, api.ResponsesPath
	if q.route == evalAskRoute {
		route, path = evalAskRoute, evalAskPath
	}
	row := evalAgentStructuredAnswer{evalAgentMetadata: metadata, Route: route,
		VisibleEvidence: []agent.EvalEvidence{}, SearchLegs: []map[string]int{}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, path, bytes.NewReader(q.answer))
	if err != nil {
		row.ErrorClass = "request"
		return row, err
	}
	req.Header.Set("Content-Type", "application/json")
	w := evalAgentAnswerWriter{header: make(http.Header), status: http.StatusOK}
	handler.ServeHTTP(&w, req)
	row.recordTelemetry(observation)
	row.evalEmbeddingCounts = stats.counts()
	if transport != nil {
		row.Calls = transport.TakeCalls(q.id)
	}
	row.MS, row.HTTPStatus = time.Since(started).Milliseconds(), w.status
	row.PreCleaningReply = observation.AnswerText
	if observation.Evidence != nil {
		row.VisibleEvidence = observation.Evidence
	}
	if observation.SearchLegs != nil {
		row.SearchLegs = observation.SearchLegs
	}
	var response struct {
		Contract string   `json:"contract"`
		Error    string   `json:"error"`
		Status   string   `json:"status"`
		Warnings []string `json:"warnings"`
	}
	if err := json.Unmarshal(w.Bytes(), &response); err != nil {
		row.ErrorClass, row.ResponseText = "decode", w.String()
	} else {
		row.Response = w.Bytes()
		if route == evalResponsesRoute && w.status < 400 && (response.Contract != evalResponsesContract ||
			response.Status != "completed" && response.Status != "incomplete" && response.Status != "failed") {
			row.ErrorClass = "decode"
		}
	}
	if class, permanent := agent.EvalErrorClass(observation.Err); permanent {
		row.ErrorClass = class
		return row, fmt.Errorf("answer %q stopped on a permanent provider error (class %s)", q.id, class)
	} else if row.ErrorClass == "decode" {
		return row, fmt.Errorf("answer %q: could not decode handler response", q.id)
	} else if w.status == http.StatusGatewayTimeout || errors.Is(ctx.Err(), context.DeadlineExceeded) {
		row.ErrorClass = "timeout"
	} else if class != "" {
		if class == "other" && w.status == http.StatusBadGateway && response.Error != "" {
			class = response.Error
		}
		row.ErrorClass = class
	} else if observation.Unanswered != "" {
		row.ErrorClass = observation.Unanswered
	} else if w.status >= 400 {
		row.ErrorClass = response.Error
		if row.ErrorClass == "" {
			row.ErrorClass = "http"
		}
	} else if w.status == http.StatusOK && (response.Status == "incomplete" || response.Status == "failed") {
		row.ErrorClass = "incomplete"
		for _, outcome := range []string{"final_turn_failed", "no_answer", "truncated"} {
			if slices.Contains(response.Warnings, outcome) {
				row.ErrorClass = outcome
				break
			}
		}
	}
	return row, nil
}

// evalAgentAnswerWriter captures the JSON handler's status and complete body in process.
type evalAgentAnswerWriter struct {
	bytes.Buffer
	header http.Header
	status int
}

func (w *evalAgentAnswerWriter) Header() http.Header  { return w.header }
func (w *evalAgentAnswerWriter) WriteHeader(code int) { w.status = code }

func readEvalAgentQuestions(opt evalAgentOptions, cfg config.AgentConfig) ([]evalAgentQuestion, error) {
	f, err := os.Open(opt.questions)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var onlyIDs []string
	if opt.only != "" {
		onlyIDs = strings.Split(opt.only, ",")
	}
	selected := make(map[string]bool, len(onlyIDs))
	for i, id := range onlyIDs {
		id = strings.TrimSpace(id)
		onlyIDs[i] = id
		selected[id] = true
	}
	var questions []evalAgentQuestion
	ids := make(map[string]bool)
	outputIDs := make(map[string]bool)
	addOutputID := func(id string) error {
		if outputIDs[id] {
			return fmt.Errorf("duplicate question output id %q", id)
		}
		outputIDs[id] = true
		return nil
	}
	selectID := func(id string) bool { return len(onlyIDs) == 0 || selected[id] }
	err = scanEvalJSONL(f, func(raw []byte) error {
		turns, routes, err := evalgate.ReadQuestionTurns(raw)
		if err != nil {
			return err
		}
		if len(routes) != 0 {
			if opt.route != evalResponsesRoute {
				return errors.New("routes require --route responses")
			}
			if !cfg.AskView {
				return errors.New("routes require GKG_AGENT_ASK_VIEW=true")
			}
		}
		if opt.route == evalResponsesRoute {
			var row struct {
				ID string `json:"id"`
			}
			if err := json.Unmarshal(raw, &row); err != nil {
				return err
			}
			if strings.TrimSpace(row.ID) == "" || ids[row.ID] {
				return errors.New("question needs a unique nonempty id")
			}
			ids[row.ID] = true
			if len(turns) == 0 {
				if err := addOutputID(row.ID); err != nil {
					return err
				}
			}
			for i := range turns {
				if err := addOutputID(evalgate.TurnID(row.ID, i+1)); err != nil {
					return err
				}
			}
			if selectID(row.ID) {
				// The production handler owns request decoding and validation.
				payload, err := evalResponsesPayload(raw)
				if err != nil {
					return err
				}
				if len(turns) != 0 {
					payload, err = evalAgentChainPayload(payload)
					if err != nil {
						return fmt.Errorf("chain %q: %w", row.ID, err)
					}
				}
				questions = append(questions, evalAgentQuestion{id: row.ID, answer: payload, turns: turns, routes: routes})
			}
			return nil
		}
		var row struct {
			ID              string  `json:"id"`
			Question        string  `json:"question"`
			Domain          string  `json:"domain"`
			SSE             *bool   `json:"sse"`
			ReasoningEffort *string `json:"reasoning_effort"`
		}
		if err := json.Unmarshal(raw, &row); err != nil {
			return err
		}
		if turns != nil {
			return errors.New("turns require --route responses")
		}
		if strings.TrimSpace(row.ID) == "" || ids[row.ID] || row.SSE == nil {
			return errors.New("question needs a unique nonempty id and a boolean sse field")
		}
		ids[row.ID] = true
		if !selectID(row.ID) {
			return nil
		}
		var generation *agent.GenerationSettings
		if row.ReasoningEffort != nil {
			generation = &agent.GenerationSettings{ReasoningEffort: row.ReasoningEffort}
		}
		req, err := agent.NormalizeEvalAsk(cfg, agent.AskRequest{Question: row.Question, Domain: row.Domain, Generation: generation})
		if err != nil {
			return fmt.Errorf("ask %q: %w", row.ID, err)
		}
		questions = append(questions, evalAgentQuestion{id: row.ID, ask: req, sse: *row.SSE})
		return nil
	}, nil)
	if err != nil {
		return nil, err
	}
	if len(ids) == 0 {
		return nil, errors.New("no questions")
	}
	for _, id := range onlyIDs {
		if !ids[id] {
			return nil, fmt.Errorf("unknown --only id %q", id)
		}
	}
	return questions, nil
}

// evalResponsesPayload removes the eval ID while retaining production fields,
// including duplicate fields and raw values for the handler to validate.
func evalResponsesPayload(raw []byte) ([]byte, error) {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	if _, err := decoder.Token(); err != nil {
		return nil, err
	}
	payload := []byte{'{'}
	for decoder.More() {
		token, err := decoder.Token()
		if err != nil {
			return nil, err
		}
		field, ok := token.(string)
		if !ok {
			return nil, errors.New("response evaluation row must be an object")
		}
		var value json.RawMessage
		if err := decoder.Decode(&value); err != nil {
			return nil, err
		}
		if strings.EqualFold(field, "id") {
			continue
		}
		if len(payload) > 1 {
			payload = append(payload, ',')
		}
		name, _ := json.Marshal(field)
		payload = append(payload, name...)
		payload = append(payload, ':')
		payload = append(payload, value...)
	}
	return append(payload, '}'), nil
}

func openEvalAgentResume(opt evalAgentOptions, model string, ledgerFiles ...os.FileInfo) (*os.File, map[string]*evalgate.ChainRecord, error) {
	f, err := os.OpenFile(opt.out, os.O_RDWR|os.O_APPEND, 0)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	outInfo, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, nil, fmt.Errorf("stat answers: %w", err)
	}
	// Locking an output that aliases the ledger would deadlock on ledger open.
	for _, ledgerInfo := range ledgerFiles {
		if os.SameFile(outInfo, ledgerInfo) {
			_ = f.Close()
			return nil, nil, errors.New("answer output and ledger must be different files")
		}
	}
	if err := llmusage.LockOutput(f); err != nil {
		_ = f.Close()
		return nil, nil, fmt.Errorf("lock answer file: %w", err)
	}
	done := make(map[string]*evalgate.ChainRecord)
	err = scanEvalJSONL(f, func(raw []byte) error {
		var row struct {
			evalAgentMetadata
			Route *string         `json:"route"`
			Turn  json.RawMessage `json:"turn"`
		}
		if err := json.Unmarshal(raw, &row); err != nil {
			return err
		}
		if row.Arm != opt.arm || row.Model != model || row.Manifest != opt.manifest {
			return errors.New("answer arm, model or manifest mismatch")
		}
		route := evalAskRoute // Existing ask rows predate the route flag.
		if row.Route != nil {
			route = *row.Route
		}
		// An invocation rooted in responses can also contain ask chain turns.
		// Resume verifies each saved turn against the frozen route by ordinal.
		if route != opt.route && !(opt.route == evalResponsesRoute && route == evalAskRoute && row.Turn != nil) {
			return fmt.Errorf("answer route mismatch: row has %q, requested %q", route, opt.route)
		}
		if row.SnapshotID != opt.snapshotID {
			return errors.New("answer snapshot id mismatch")
		}
		if row.SettingsHash != opt.settingsHash {
			return errors.New("answer settings hash mismatch")
		}
		if _, duplicate := done[row.ID]; row.ID == "" || duplicate {
			return errors.New("missing or duplicate answer id")
		}
		if row.Engine.Digest == "" {
			return errors.New("answer engine digest missing; use a new answer file and run id")
		}
		if row.Engine.Digest != opt.engineDigest {
			return errors.New("answer engine digest mismatch; use a new answer file and run id")
		}
		if (opt.bindInvocation || row.Turn != nil || row.RunID != "") && (row.RunID == "" || row.RunID != opt.runID) {
			return errors.New("answer invocation run id mismatch")
		}
		var saved *evalgate.ChainRecord
		if row.Turn != nil {
			saved = new(evalgate.ChainRecord)
			if err := json.Unmarshal(raw, saved); err != nil {
				return err
			}
		}
		done[row.ID] = saved
		return nil
	}, nil)
	if err != nil {
		_ = f.Close()
		return nil, nil, err
	}
	return f, done, nil
}

func askEvalAgentStream(ctx context.Context, server *agent.Server, q evalAgentQuestion, counts *evalAgentSSE) (agent.AskResponse, agent.EvalObservation, error) {
	payload, err := json.Marshal(q.ask)
	if err != nil {
		return agent.AskResponse{}, agent.EvalObservation{}, err
	}
	handler := server.AskHandler()
	observed := make(chan agent.EvalObservation, 1)
	// Use a real loopback HTTP connection while keeping httptest (which
	// imports testing) out of the gkg binary.
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return agent.AskResponse{}, agent.EvalObservation{}, err
	}
	const path = evalAskPath
	// Authenticate the ephemeral loopback listener before running a metered ask.
	authorization := "Bearer " + rand.Text()
	mux := http.NewServeMux()
	mux.Handle("POST "+path, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != authorization {
			http.Error(w, "Unauthorized", http.StatusUnauthorized)
			return
		}
		var observation agent.EvalObservation
		askCtx := withEvalAgentRequest(r.Context(), q.id, &observation)
		handler.ServeHTTP(w, r.WithContext(askCtx))
		observed <- observation
	}))
	local := &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second,
		BaseContext: func(net.Listener) context.Context { return ctx }}
	go func() { _ = local.Serve(listener) }()
	transport := &http.Transport{}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+listener.Addr().String()+path, bytes.NewReader(payload))
	var answer agent.AskResponse
	if err == nil {
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "text/event-stream")
		req.Header.Set("Authorization", authorization)
		var resp *http.Response
		resp, err = client.Do(req)
		if err == nil {
			contentType, _, _ := strings.Cut(resp.Header.Get("Content-Type"), ";")
			switch {
			case resp.StatusCode != http.StatusOK:
				err = fmt.Errorf("agent stream handler returned HTTP %d", resp.StatusCode)
			case contentType != "text/event-stream":
				err = fmt.Errorf("agent stream handler returned Content-Type %q", contentType)
			default:
				answer, err = readEvalAgentSSE(resp.Body, counts)
			}
			_ = resp.Body.Close()
		}
	}
	// Wait for the handler (and any active ask) before reading observations
	// or checking the ledger. Shutdown also closes the loopback listener.
	_ = local.Shutdown(context.Background())
	var observation agent.EvalObservation
	select {
	case observation = <-observed:
		if observation.Err != nil {
			err = observation.Err
		}
	default: // The local request was canceled before reaching the handler.
	}
	return answer, observation, err
}

func readEvalAgentSSE(body io.Reader, counts *evalAgentSSE) (agent.AskResponse, error) {
	reader := bufio.NewReader(body)
	var event string
	var data strings.Builder
	var answer agent.AskResponse
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			if !errors.Is(err, io.EOF) {
				return agent.AskResponse{}, err
			}
			if counts.Done == 0 {
				return agent.AskResponse{}, errors.New("agent stream ended without a parsed done event")
			}
			return answer, nil
		}
		line = strings.TrimRight(line, "\r\n")
		switch {
		case strings.HasPrefix(line, "event:"):
			event = strings.TrimPrefix(strings.TrimPrefix(line, "event:"), " ")
		case strings.HasPrefix(line, "data:"):
			data.WriteString(strings.TrimPrefix(strings.TrimPrefix(line, "data:"), " "))
			data.WriteByte('\n')
		case line == "" && event != "":
			counts.Last = event
			switch event {
			case "tool":
				counts.Tool++
			case "delta":
				counts.Delta++
			case "error":
				counts.Error++
			case "done":
				var parsed *agent.AskResponse
				if json.Unmarshal([]byte(data.String()), &parsed) == nil && parsed != nil {
					counts.Done++
					answer = *parsed
				}
			}
			event = ""
			data.Reset()
		}
	}
}
