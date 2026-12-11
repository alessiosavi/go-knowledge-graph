// Package api implements the gkg HTTP surface: ingestion, documents,
// search, entities, traversal, the guarded read-only cypher endpoint, the
// embedded web UI (/ui/), interactive API docs (/docs/), health probes
// (/healthz, /readyz) and the Prometheus scrape (/metrics).
package api

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/alessiosavi/go-knowledge-graph/internal/apidocs"
	"github.com/alessiosavi/go-knowledge-graph/internal/config"
	"github.com/alessiosavi/go-knowledge-graph/internal/graph"
	"github.com/alessiosavi/go-knowledge-graph/internal/ingest"
	"github.com/alessiosavi/go-knowledge-graph/internal/obs"
	"github.com/alessiosavi/go-knowledge-graph/internal/search"
	"github.com/alessiosavi/go-knowledge-graph/internal/webui"
)

// Submitter accepts ingestion submissions; *ingest.Pipeline implements it.
type Submitter interface {
	Submit(ctx context.Context, in ingest.Input) (ingest.Result, error)
}

// Rebuilder schedules extraction from stored chunks in the server process.
type Rebuilder interface {
	Rebuild(ctx context.Context, docID, labels string) (ingest.RebuildResult, error)
}

// jsonBodyCap bounds the JSON endpoints; ingestion submissions have their
// own config-driven cap (Ingest.MaxUploadMB).
const jsonBodyCap = 1 << 20

type graphStore interface {
	search.ProductTextStore
	GetProduct(context.Context, graph.ProductLookup) (graph.ProductDetail, error)
	PushProduct(context.Context, int64, []byte) (graph.ProductMutationResult, error)
	RemoveProduct(context.Context, string, int64) (graph.ProductMutationResult, error)
	FindProducts(context.Context, graph.ProductSearchRequest) (graph.ProductSearchResult, error)
	ListProductStores(context.Context) (graph.ProductStores, error)
	ListProductFeatures(context.Context) (graph.ProductFeatures, error)
	search.Store
	Chunks(context.Context, string) ([]graph.Chunk, error)
	DeleteChain(context.Context, string) (int, error)
	DeleteDocument(context.Context, string) error
	Document(context.Context, string) (*graph.Document, error)
	DocumentsInWindow(context.Context, graph.Status, graph.Scope, int, graph.DateWindow) ([]graph.Document, error)
	EntityViewOpts(context.Context, string, graph.ViewOptions) (graph.EntityView, error)
	ListDomains(context.Context) ([]graph.DomainCount, error)
	RenameDomain(context.Context, string, string) (graph.DomainOp, error)
	ResolveScope(context.Context, string) (graph.Scope, error)
	CreateDomain(context.Context, string, string, string) (graph.DomainOp, error)
	SetDomainParent(context.Context, string, string) (graph.DomainOp, error)
	RunReadQuery(context.Context, string, map[string]any, int) (graph.QueryResult, error)
	TraverseOpts(context.Context, string, string, string, int, int, graph.ViewOptions) (graph.Subgraph, error)
}

// Server serves the /v1 REST surface over a graph store and an ingestion
// submission sink.
type Server struct {
	cfg     config.Config
	store   graphStore
	in      Submitter
	emb     search.QueryEmbedder
	extra   []mount
	metrics *obs.Metrics
	ready   func(context.Context) error
}

// mount is an extra handler registered under a pattern.
type mount struct {
	pattern string
	handler http.Handler
}

// NewServer wires the REST surface. store is the open graph store; in
// accepts ingestion submissions (nil answers 501 on POST /v1/ingest).
func NewServer(cfg config.Config, store *graph.Store, in Submitter) *Server {
	s := &Server{cfg: cfg, in: in}
	if store != nil {
		s.store = store
	}
	return s
}

// Mount registers an extra handler under pattern (e.g. the MCP streamable
// endpoint); the bearer policy applies to it like any other non-exempt
// path. Call it before Handler().
func (s *Server) Mount(pattern string, h http.Handler) {
	s.extra = append(s.extra, mount{pattern: pattern, handler: h})
}

// SetEmbedder attaches the optional query embedder used by the search
// endpoint's entity vector leg; nil (the default) keeps search text-only.
func (s *Server) SetEmbedder(emb search.QueryEmbedder) {
	s.emb = emb
}

// SetMetrics attaches the Prometheus registry served at /metrics.
func (s *Server) SetMetrics(m *obs.Metrics) {
	s.metrics = m
}

// SetReady attaches the readiness probe behind /readyz (typically the graph
// store's Ping); without one, /readyz answers 503 (fail-closed).
func (s *Server) SetReady(fn func(context.Context) error) {
	s.ready = fn
}

// Handler returns the routed surface with bearer authentication applied
// and one request log record per call.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	for _, route := range s.routes() {
		h := route.handler
		if pathStart := strings.IndexByte(route.pattern, '/'); s.metrics != nil && pathStart >= 0 &&
			strings.HasPrefix(route.pattern[pathStart:], "/v1/") {
			h = s.metrics.MeasureREST(route.pattern, h)
		}
		mux.Handle(route.pattern, h)
	}
	guarded := s.withAuth(mux)
	logged := obs.RequestLogger(nil)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Apply the docs policy before auth and routing, including redirects,
		// errors and requests for unknown, non-exempt documentation assets.
		if r.URL.Path == "/docs" || strings.HasPrefix(r.URL.Path, "/docs/") {
			w.Header().Set("Content-Security-Policy", apidocs.ContentSecurityPolicy)
		}
		guarded.ServeHTTP(w, r)
	}))
	return s.withResponseCaller(logged)
}

const ResponsesPath = "/v1/agent/responses"

func isResponsesRequest(method, path string) bool {
	if path == ResponsesPath {
		return method == http.MethodPost || method == http.MethodDelete
	}
	id, ok := strings.CutPrefix(path, ResponsesPath+"/")
	return ok && id != "" && !strings.Contains(id, "/") &&
		(method == http.MethodGet || method == http.MethodHead || method == http.MethodDelete)
}

func (s *Server) withResponseCaller(next http.Handler) http.Handler {
	key := s.cfg.Server.EdgeAssertionKey
	configured := key != "" && key != s.cfg.Server.APIKey
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if isResponsesRequest(r.Method, r.URL.Path) {
			identity := obs.ResponsePrincipal{Name: "direct", Source: obs.ResponseCallerDirect}
			assertion := r.Header.Values("X-Gkg-Edge-Assertion")
			caller := r.Header.Values("X-Gkg-Caller")
			if configured && len(assertion) == 1 && len(caller) == 1 && caller[0] != "" &&
				subtle.ConstantTimeCompare([]byte(assertion[0]), []byte(key)) == 1 {
				identity = obs.ResponsePrincipal{Name: caller[0], Source: obs.ResponseCallerEdgeAttested}
			}
			// Start the ask before auth so bearer rejections also carry its ID.
			ctx, ask := obs.StartAgentAsk(obs.WithResponseCaller(r.Context(), identity), s.cfg, obs.AgentRouteResponses)
			w.Header().Set(obs.AgentAskIDHeader, ask.ID)
			r = r.WithContext(ctx)
		}
		next.ServeHTTP(w, r)
	})
}

// RoutePatterns returns the registered method/path patterns, including extra
// mounts. The OpenAPI drift guard uses the same table as Handler. GET patterns
// also serve HEAD implicitly via net/http; the spec lists the explicit methods.
func (s *Server) RoutePatterns() []string {
	routes := s.routes()
	patterns := make([]string, 0, len(routes))
	for _, route := range routes {
		patterns = append(patterns, route.pattern)
	}
	return patterns
}

func (s *Server) routes() []mount {
	routes := []mount{
		{"GET /healthz", http.HandlerFunc(s.handleHealthz)},
		{"GET /readyz", http.HandlerFunc(s.handleReadyz)},
		{"POST /v1/ingest", http.HandlerFunc(s.handleIngest)},
		{"POST /v1/admin/rebuild", http.HandlerFunc(s.handleAdminRebuild)},
		{"GET /v1/domains", s.withReadTimeout(s.handleDomains)},
		{"POST /v1/admin/domains/move", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			r.SetPathValue("action", "move")
			s.handleDomainAdmin(w, r)
		})},
		{"POST /v1/admin/domains/merge", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			r.SetPathValue("action", "merge")
			s.handleDomainAdmin(w, r)
		})},
		{"POST /v1/admin/domains/rename", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			r.SetPathValue("action", "rename")
			s.handleDomainAdmin(w, r)
		})},
		{"POST /v1/admin/domains/create", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			r.SetPathValue("action", "create")
			s.handleDomainAdmin(w, r)
		})},
		{"POST /v1/admin/domains/parent", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			r.SetPathValue("action", "parent")
			s.handleDomainAdmin(w, r)
		})},
		{"POST /v1/admin/domains/undo", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			r.SetPathValue("action", "undo")
			s.handleDomainAdmin(w, r)
		})},
		{"GET /v1/documents", s.withReadTimeout(s.handleDocuments)},
		{"GET /v1/documents/{id}", s.withReadTimeout(s.handleDocument)},
		{"GET /v1/documents/{id}/status", s.withReadTimeout(s.handleStatus)},
		{"DELETE /v1/documents/{id}", http.HandlerFunc(s.handleDocumentDelete)},
		{"GET /v1/documents/{id}/content", s.withReadTimeout(s.handleDocumentContent)},
		{"GET /v1/products/{id}", s.withReadTimeout(s.handleProduct)},
		{"GET /v1/products", s.withReadTimeout(s.handleProduct)},
		{"PUT /v1/products", http.HandlerFunc(s.handleProductPut)},
		{"DELETE /v1/products", http.HandlerFunc(s.handleProductDelete)},
		{"GET /v1/products/stores", s.withReadTimeout(s.handleProductStores)},
		{"POST /v1/products/search", s.withReadTimeout(s.handleProductSearch)},
		{"GET /v1/features", s.withReadTimeout(s.handleProductFeatures)},
		{"POST /v1/search", s.withReadTimeout(s.handleSearch)},
		{"GET /v1/entities/{id}", s.withReadTimeout(s.handleEntity)},
		{"POST /v1/traverse", s.withReadTimeout(s.handleTraverse)},
		{"POST /v1/cypher", http.HandlerFunc(s.handleCypher)},
		{"GET /ui", http.RedirectHandler("/ui/", http.StatusMovedPermanently)},
		{"GET /ui/", http.StripPrefix("/ui/", webui.Handler())},
		{"GET /docs", http.RedirectHandler("/docs/", http.StatusMovedPermanently)},
		{"GET /docs/", http.StripPrefix("/docs", apidocs.Handler())},
	}
	if s.metrics != nil {
		routes = append(routes, mount{"GET /metrics", s.metrics.Handler()})
	}
	return append(routes, s.extra...)
}

func (s *Server) withReadTimeout(next http.HandlerFunc) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), s.cfg.Limits.ReadTimeout())
		defer cancel()
		next(w, r.WithContext(ctx))
	})
}

// handleHealthz is the process liveness probe.
func (s *Server) handleHealthz(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

// handleReadyz probes the wired dependency (Memgraph connectivity);
// fail-closed without one.
func (s *Server) handleReadyz(w http.ResponseWriter, r *http.Request) {
	if s.ready == nil {
		writeError(w, http.StatusServiceUnavailable, "unavailable", "no readiness probe wired")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
	defer cancel()
	if err := s.ready(ctx); err != nil {
		// The probe is auth-exempt: log the full error, answer generically.
		slog.Warn("readyz probe failed", "err", err)
		writeError(w, http.StatusServiceUnavailable, "unavailable", "dependency unavailable")
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ready"})
}

// authExempt lists the paths that never require the bearer token: the
// health probes, metrics, the UI shell, and API documentation. The UI shell
// must load in a browser without the key — a top-level navigation cannot
// attach an Authorization header — so the page can ask for the key it then
// sends on its fetches. Everything with data behind it (/v1/*, /mcp) stays
// guarded. Keep the shell list in sync with internal/webui/assets (pinned
// by TestAssetsFileSet and TestUIBearerPolicy). Docs assets are pinned by
// internal/apidocs TestAssetsFileSet and TestDocsBearerPolicy.
func authExempt(path string) bool {
	switch path {
	case "/healthz", "/readyz", "/metrics":
		return true
	case "/ui", "/ui/", "/ui/index.html", "/ui/app.css", "/ui/app.js":
		return true
	case "/docs", "/docs/", "/docs/index.html", "/docs/swagger-ui.css", "/docs/swagger-ui-bundle.js", "/docs/swagger-initializer.js", "/docs/openapi.yaml":
		return true
	}
	return false
}

// withAuth enforces the static bearer token when Server.APIKey is set.
func (s *Server) withAuth(next http.Handler) http.Handler {
	key := s.cfg.Server.APIKey
	if key == "" {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if authExempt(r.URL.Path) {
			next.ServeHTTP(w, r)
			return
		}
		scheme, token, ok := strings.Cut(r.Header.Get("Authorization"), " ")
		if !ok || !strings.EqualFold(scheme, "Bearer") || subtle.ConstantTimeCompare([]byte(token), []byte(key)) != 1 {
			writeError(w, http.StatusUnauthorized, "unauthorized", "missing or invalid bearer token")
			return
		}
		next.ServeHTTP(w, r)
	})
}

// errorBody is the JSON error shape shared by every endpoint.
type errorBody struct {
	Error  string `json:"error"`
	Detail string `json:"detail"`
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, code int, kind, detail string) {
	writeJSON(w, code, errorBody{Error: kind, Detail: detail})
}

// writeStoreError maps a store error onto a status and writes the body.
func writeStoreError(w http.ResponseWriter, err error, what string) {
	writeStoreErrorStatus(w, storeErrStatus(err), err, what)
}

func writeStoreErrorStatus(w http.ResponseWriter, status int, err error, what string) {
	writeError(w, status, "store_error", fmt.Sprintf("%s: %v", what, err))
}

func writeReadError(w http.ResponseWriter, ctx context.Context, err error, what string) {
	if !writeQueryTimeout(w, ctx, err) {
		writeStoreError(w, err, what)
	}
}

func writeQueryTimeout(w http.ResponseWriter, ctx context.Context, err error) bool {
	if !graph.IsQueryTimeout(ctx, err) {
		return false
	}
	writeError(w, http.StatusGatewayTimeout, "query_timeout", graph.ErrQueryTimeout.Error())
	return true
}

// storeErrStatus maps store errors onto HTTP statuses.
func storeErrStatus(err error) int {
	switch {
	case errors.Is(err, graph.ErrNotFound):
		return http.StatusNotFound
	case errors.Is(err, context.DeadlineExceeded):
		return http.StatusGatewayTimeout
	default:
		return http.StatusInternalServerError
	}
}

// storeOr503 writes the availability error when no store is wired and
// reports whether the handler may proceed.
func (s *Server) storeOr503(w http.ResponseWriter) bool {
	if s.store == nil {
		writeError(w, http.StatusServiceUnavailable, "unavailable", "graph store not wired")
		return false
	}
	return true
}

// readJSON decodes a JSON request body bounded by maxBytes, writing the
// error response itself. An oversized body is a 413; a malformed one a 400.
func readJSON(w http.ResponseWriter, r *http.Request, maxBytes int64, dst any) bool {
	r.Body = http.MaxBytesReader(w, r.Body, maxBytes)
	if err := json.NewDecoder(r.Body).Decode(dst); err != nil {
		if isTooLarge(err) {
			writeError(w, http.StatusRequestEntityTooLarge, "body_too_large", fmt.Sprintf("request body exceeds %d bytes", maxBytes))
			return false
		}
		writeError(w, http.StatusBadRequest, "invalid_json", err.Error())
		return false
	}
	return true
}

// isTooLarge reports whether err is (or wraps) the body-cap error from
// http.MaxBytesReader; multipart parsing wraps it in prose of its own.
func isTooLarge(err error) bool {
	var mbe *http.MaxBytesError
	if errors.As(err, &mbe) {
		return true
	}
	return strings.Contains(err.Error(), "request body too large")
}
