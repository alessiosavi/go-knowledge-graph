// Package obs provides the observability primitives: a Prometheus
// registry with pipeline and request metrics, JSON structured logs
// and the request logging middleware. The HTTP probes that expose this
// state (/healthz, /readyz, /metrics) live on the api mux.
package obs

import (
	"errors"
	"io"
	"log/slog"
	"net/http"
	"os"
	"time"

	"github.com/alessiosavi/go-knowledge-graph/internal/argerr"
	"github.com/alessiosavi/go-knowledge-graph/internal/llmauth"
	"github.com/alessiosavi/go-knowledge-graph/internal/textclean"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

// Metrics is the process registry with pipeline and request metrics.
// It structurally implements the ingest pipeline's metrics
// interface; a nil *Metrics is never wired (callers check before use).
type Metrics struct {
	reg *prometheus.Registry

	documents           *prometheus.CounterVec
	ingestDuplicates    *prometheus.CounterVec
	chunks              prometheus.Counter
	entities            prometheus.Counter
	facts               prometheus.Counter
	factsDropped        prometheus.Counter
	stickyRejections    prometheus.Counter
	ambiguousRelations  *prometheus.CounterVec
	hygieneDropped      *prometheus.CounterVec
	hygieneRenamed      prometheus.Counter
	textClean           *prometheus.CounterVec
	judgeVerdicts       *prometheus.CounterVec
	judgeFailures       prometheus.Counter
	judgeFailureClasses *prometheus.CounterVec
	judgeCache          *prometheus.CounterVec
	judgeInput          *prometheus.CounterVec
	extractorErrors     prometheus.Counter
	extractSeconds      prometheus.Histogram
	judgeSeconds        prometheus.Histogram
	requestDuration     *prometheus.HistogramVec
	writeLockWait       prometheus.Histogram
	productText         productTextMetrics
	chunkVectors        chunkVectorMetrics
}

// New builds the registry and registers every metric.
func New() *Metrics { return NewWithJudgeFailureClasses(false) }

// NewWithJudgeFailureClasses enables classified failures for the GCP judge.
// Static deployments retain the original unlabeled counter.
func NewWithJudgeFailureClasses(classify bool) *Metrics {
	reg := prometheus.NewRegistry()
	m := &Metrics{
		reg:          reg,
		productText:  newProductTextMetrics(reg),
		chunkVectors: newChunkVectorMetrics(reg),
		documents: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "documents_total",
			Help: "Documents by pipeline status transition.",
		}, []string{"status"}),
		ingestDuplicates: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "gkg_ingest_duplicates_total",
			Help: "Binary submissions skipped after an exact content match.",
		}, []string{"kind"}),
		chunks: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "chunks_total",
			Help: "Chunks written across processed documents.",
		}),
		entities: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "entities_total",
			Help: "Entities merged into the graph.",
		}),
		facts: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "facts_total",
			Help: "Fact edges written across processed documents.",
		}),
		factsDropped: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "facts_dropped_total",
			Help: "Facts dropped below the store floor.",
		}),
		stickyRejections: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "gkg_sticky_rejections_total",
			Help: "Facts suppressed at ingest by a prior rejection on an unchanged chunk.",
		}),
		ambiguousRelations: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "gkg_ambiguous_relations_total", Help: "Ambiguous relation diagnostics by binding outcome before ingest hygiene.",
		}, []string{"outcome"}),
		hygieneDropped: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "gkg_hygiene_dropped_total", Help: "Entity mentions dropped by hygiene rule.",
		}, []string{"rule"}),
		hygieneRenamed: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "gkg_hygiene_renamed_total", Help: "Entity mentions renamed by hygiene.",
		}),
		textClean: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "gkg_text_clean_total", Help: "Text cleaning counts by step across admitted documents.",
		}, []string{"step"}),
		judgeVerdicts: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "judge_verdicts_total",
			Help: "Judge verdicts by status.",
		}, []string{"status"}),
		judgeCache: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "judge_cache_total",
			Help: "Verdict-cache lookups by result: hit, miss, read_error, write_error.",
		}, []string{"result"}),
		judgeInput: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "judge_input_total",
			Help: "Stored judge input failures by result: encode_error, invalid.",
		}, []string{"result"}),
		extractorErrors: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "extractor_errors_total",
			Help: "Extractor calls that failed.",
		}),
		extractSeconds: prometheus.NewHistogram(prometheus.HistogramOpts{
			Name: "extract_seconds",
			Help: "Extractor call latency in seconds.",
		}),
		judgeSeconds: prometheus.NewHistogram(prometheus.HistogramOpts{
			Name: "judge_seconds",
			Help: "Judge verification latency in seconds, including cache lookups.",
		}),
		requestDuration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "gkg_request_duration_seconds",
			Help:    "Duration of a REST route handler or tool call in seconds.",
			Buckets: []float64{.005, .01, .025, .05, .1, .25, .5, 1, 2.5, 5, 10, 30, 60},
		}, []string{"surface", "op", "outcome"}),
		writeLockWait: prometheus.NewHistogram(prometheus.HistogramOpts{
			Name:    "gkg_store_write_lock_wait_seconds",
			Help:    "Time spent waiting to acquire the store write lock in seconds.",
			Buckets: []float64{.000001, .00001, .0001, .001, .005, .01, .025, .05, .1, .25, .5, 1, 2.5, 5, 10, 30, 60},
		}),
	}
	judgeFailures := prometheus.CounterOpts{
		Name: "judge_failures_total",
		Help: "Judge calls that failed (fact left unverified).",
	}
	if classify {
		m.judgeFailureClasses = prometheus.NewCounterVec(judgeFailures, []string{"class"})
		for _, class := range []string{llmauth.PermanentClass, llmauth.TransientClass, "provider"} {
			m.judgeFailureClasses.WithLabelValues(class)
		}
		reg.MustRegister(m.judgeFailureClasses)
	} else {
		m.judgeFailures = prometheus.NewCounter(judgeFailures)
		reg.MustRegister(m.judgeFailures)
	}
	reg.MustRegister(m.documents, m.ingestDuplicates, m.chunks, m.entities, m.facts, m.factsDropped, m.stickyRejections, m.ambiguousRelations,
		m.hygieneDropped, m.hygieneRenamed, m.textClean, m.judgeVerdicts, m.judgeCache, m.judgeInput, m.extractorErrors, m.extractSeconds, m.judgeSeconds,
		m.requestDuration, m.writeLockWait)
	return m
}

// Registry returns the registry (test assertions and custom collectors).
func (m *Metrics) Registry() *prometheus.Registry { return m.reg }

// Handler serves the Prometheus scrape for the registry.
func (m *Metrics) Handler() http.Handler {
	return promhttp.HandlerFor(m.reg, promhttp.HandlerOpts{})
}

// IngestDuplicate counts one binary content shortcut by match kind.
func (m *Metrics) IngestDuplicate(kind string) { m.ingestDuplicates.WithLabelValues(kind).Inc() }

// DocumentStatus counts one status transition of a document.
func (m *Metrics) DocumentStatus(status string) { m.documents.WithLabelValues(status).Inc() }

// Chunks counts written chunks.
func (m *Metrics) Chunks(n int) {
	if n > 0 {
		m.chunks.Add(float64(n))
	}
}

// Entities counts merged entities.
func (m *Metrics) Entities(n int) {
	if n > 0 {
		m.entities.Add(float64(n))
	}
}

// Facts counts typed fact edges written directly or promoted from candidates.
func (m *Metrics) Facts(n int) {
	if n > 0 {
		m.facts.Add(float64(n))
	}
}

// FactsDropped counts facts dropped below the store floor.
func (m *Metrics) FactsDropped(n int) {
	if n > 0 {
		m.factsDropped.Add(float64(n))
	}
}

// StickyRejections counts facts suppressed by audits on unchanged chunks.
func (m *Metrics) StickyRejections(n int) { m.stickyRejections.Add(float64(n)) }

// AmbiguousRelations counts how ingest handled ambiguous relation diagnostics.
func (m *Metrics) AmbiguousRelations(bound, withheld int) {
	if bound > 0 {
		m.ambiguousRelations.WithLabelValues("bound").Add(float64(bound))
	}
	if withheld > 0 {
		m.ambiguousRelations.WithLabelValues("withheld").Add(float64(withheld))
	}
}

// HygieneDropped counts entity mentions removed by one rule.
func (m *Metrics) HygieneDropped(rule string, n int) {
	if n > 0 {
		m.hygieneDropped.WithLabelValues(rule).Add(float64(n))
	}
}

// HygieneRenamed counts entity mentions whose name was normalized.
func (m *Metrics) HygieneRenamed(n int) {
	if n > 0 {
		m.hygieneRenamed.Add(float64(n))
	}
}

// TextClean adds the cleaning counts from one admitted document.
func (m *Metrics) TextClean(stats textclean.Stats) {
	m.textClean.WithLabelValues("invalid_utf8").Add(float64(stats.InvalidUTF8))
	m.textClean.WithLabelValues("controls").Add(float64(stats.Controls))
	m.textClean.WithLabelValues("bidi_controls").Add(float64(stats.BidiControls))
	m.textClean.WithLabelValues("glyph_lines").Add(float64(stats.GlyphLines))
	m.textClean.WithLabelValues("leader_runs").Add(float64(stats.LeaderRuns))
	m.textClean.WithLabelValues("fffd_removed").Add(float64(stats.FFFDRemoved))
	m.textClean.WithLabelValues("fffd_remaining").Add(float64(stats.FFFDRemaining))
}

// JudgeVerdict counts one verdict by status.
func (m *Metrics) JudgeVerdict(status string) { m.judgeVerdicts.WithLabelValues(status).Inc() }

// JudgeFailure counts one failed judge call.
func (m *Metrics) JudgeFailure(class string) {
	if m.judgeFailureClasses == nil {
		m.judgeFailures.Inc()
		return
	}
	if class == "" {
		class = "provider"
	}
	m.judgeFailureClasses.WithLabelValues(class).Inc()
}

// JudgeCache counts one verdict-cache result.
func (m *Metrics) JudgeCache(result string) { m.judgeCache.WithLabelValues(result).Inc() }

// JudgeInput counts encoding or replay validation failures on opted-in edges.
func (m *Metrics) JudgeInput(result string) { m.judgeInput.WithLabelValues(result).Inc() }

// ExtractorError counts one failed extractor call.
func (m *Metrics) ExtractorError() { m.extractorErrors.Inc() }

// ExtractSeconds observes one extractor call duration.
func (m *Metrics) ExtractSeconds(seconds float64) { m.extractSeconds.Observe(seconds) }

// JudgeSeconds observes one judge verification duration, including cache lookups.
func (m *Metrics) JudgeSeconds(seconds float64) { m.judgeSeconds.Observe(seconds) }

const (
	OutcomeOK          = "ok"
	OutcomeClientError = "client_error"
	OutcomeError       = "error"
)

// ToolOutcome classifies a typed tool error without inspecting its text.
func ToolOutcome(err error) string {
	var invalid argerr.Error
	switch {
	case err == nil:
		return OutcomeOK
	case errors.As(err, &invalid):
		return OutcomeClientError
	default:
		return OutcomeError
	}
}

// ObserveRequest records one completed operation. op must be a registered name.
func (m *Metrics) ObserveRequest(surface, op, outcome string, elapsed time.Duration) {
	m.requestDuration.WithLabelValues(surface, op, outcome).Observe(elapsed.Seconds())
}

// ObserveWriteLockWait records the time taken to acquire the store write lock.
func (m *Metrics) ObserveWriteLockWait(elapsed time.Duration) {
	m.writeLockWait.Observe(elapsed.Seconds())
}

// MeasureREST records a mounted REST handler with its ServeMux pattern.
func (m *Metrics) MeasureREST(pattern string, h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		h.ServeHTTP(rec, r)
		elapsed := time.Since(start)
		outcome := OutcomeOK
		switch {
		case rec.status >= 500:
			outcome = OutcomeError
		case rec.status >= 400:
			outcome = OutcomeClientError
		}
		m.ObserveRequest("rest", pattern, outcome, elapsed)
	})
}

// Log returns the process logger: JSON records on stderr.
func Log() *slog.Logger { return LogTo(os.Stderr) }

// LogTo returns a JSON slog logger writing to w (test support).
func LogTo(w io.Writer) *slog.Logger {
	return slog.New(slog.NewJSONHandler(w, nil))
}

// RequestLogger logs one record per request: method, path (the query string
// is deliberately not logged), response status and duration. A nil logger
// falls back to Log().
func RequestLogger(logger *slog.Logger) func(http.Handler) http.Handler {
	if logger == nil {
		logger = Log()
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			start := time.Now()
			rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
			next.ServeHTTP(rec, r)
			attrs := []slog.Attr{
				slog.String("method", r.Method),
				slog.String("path", r.URL.Path),
				slog.Int("status", rec.status),
				slog.Int64("duration_ms", time.Since(start).Milliseconds()),
			}
			if id := rec.Header().Get(AgentAskIDHeader); id != "" {
				attrs = append(attrs, slog.String("ask_id", id))
			}
			if caller := ResponseCaller(r.Context()); caller.Source != "" {
				attrs = append(attrs, slog.String("caller", caller.Name), slog.String("caller_source", string(caller.Source)))
			}
			logger.LogAttrs(r.Context(), slog.LevelInfo, "http", attrs...)
		})
	}
}

// statusRecorder records the final status, including an implicit 200 from
// writing or flushing. Unwrap lets http.ResponseController reach the
// underlying writer's optional methods.
type statusRecorder struct {
	http.ResponseWriter
	status      int
	wroteHeader bool
}

func (r *statusRecorder) WriteHeader(code int) {
	if r.wroteHeader {
		return
	}
	if code == http.StatusSwitchingProtocols || code >= 200 {
		r.wroteHeader = true
		r.status = code
	}
	r.ResponseWriter.WriteHeader(code)
}

func (r *statusRecorder) Write(p []byte) (int, error) {
	r.wroteHeader = true // Writing the body commits an implicit 200 if needed.
	return r.ResponseWriter.Write(p)
}

// Flush forwards to the underlying writer so streaming responses (SSE, the
// MCP streamable endpoint) keep working through the logging wrapper.
func (r *statusRecorder) Flush() {
	_ = r.FlushError()
}

// FlushError lets ResponseController report an underlying flush failure.
func (r *statusRecorder) FlushError() error {
	r.wroteHeader = true // Flushing also commits the response.
	return http.NewResponseController(r.ResponseWriter).Flush()
}

// Unwrap exposes the underlying writer to http.ResponseController.
func (r *statusRecorder) Unwrap() http.ResponseWriter { return r.ResponseWriter }
