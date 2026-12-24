package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/alessiosavi/go-knowledge-graph/internal/chunkread"
	"github.com/alessiosavi/go-knowledge-graph/internal/graph"
)

const (
	hierarchyQuestion  = `{"question":"What do the guides say?","domain":"guides"}`
	hierarchyChunkArgs = `{"ids":["guide-a-c0","guide-b-c0","outside-c0"],"with_products":false}`
	hierarchyLine      = "Domain scope: guides (includes subdomains: guide-a, guide-b)."
)

func withDomain(ctx context.Context, slug string) context.Context {
	return withScope(ctx, graph.Exact(slug))
}

type requestScopeStore struct {
	graphStore
	linked, relinkOnCards bool
	beforeResolve         func(context.Context)
	resolveErr            error
	resolved              []string
	hydrationScope        graph.Scope
}

func (s *requestScopeStore) ResolveScope(ctx context.Context, slug string) (graph.Scope, error) {
	s.resolved = append(s.resolved, slug)
	if s.beforeResolve != nil {
		s.beforeResolve(ctx)
	}
	scope := graph.Exact(slug)
	if slug == "guides" && s.linked {
		scope.Domains = []string{"guide-a", "guide-b", "guides"}
	}
	return scope, s.resolveErr
}

func scopeFixtureChunk(id string) graph.Chunk {
	domain := strings.TrimSuffix(id, "-c0")
	switch id {
	case hierarchyResponseChunkA:
		domain = "guide-a"
	case hierarchyResponseChunkB:
		domain = "guide-b"
	case hierarchyResponseChunkOutside:
		domain = "outside"
	}
	return graph.Chunk{ID: id, DocID: domain, Domain: domain, Text: "Passage from " + domain, DocumentTitle: "Manual " + domain}
}

func (*requestScopeStore) ChunkNeighbourhood(_ context.Context, id string, _ int) (graph.Chunk, []graph.Chunk, error) {
	return scopeFixtureChunk(id), nil, nil
}

func (*requestScopeStore) DomainStores(_ context.Context, slug string) (bool, []string, error) {
	return slug == "guides", nil, nil
}

func (s *requestScopeStore) ProductCards(_ context.Context, domain string, _ []string, _ int) (graph.ProductCards, error) {
	if domain != "guides" {
		return graph.ProductCards{}, fmt.Errorf("product cards domain = %q, want guides", domain)
	}
	if s.relinkOnCards {
		s.linked = false
	}
	return graph.ProductCards{}, nil
}

func (s *requestScopeStore) ChunkDocuments(_ context.Context, scope graph.Scope, ids []string) (map[string]graph.ChunkDocument, error) {
	s.hydrationScope = scope
	docs := make(map[string]graph.ChunkDocument)
	for _, id := range ids {
		chunk := scopeFixtureChunk(id)
		if scope.Contains(chunk.Domain) {
			docs[id] = graph.ChunkDocument{DocumentID: chunk.DocID, Title: "Guide " + chunk.DocID}
		}
	}
	return docs, nil
}

func TestAskHierarchyJourneysAndWire(t *testing.T) {
	forAskViews(t, testAskHierarchyJourneysAndWire)
}

func testAskHierarchyJourneysAndWire(t *testing.T, view bool) {
	for _, mode := range []string{"in-process", "http", "plan", "stream", "stream-plan"} {
		t.Run(mode, func(t *testing.T) {
			plan := strings.Contains(mode, "plan")
			stream := strings.HasPrefix(mode, "stream")
			var noLinkRequests [][]byte
			for _, linked := range []bool{false, true} {
				t.Run(fmt.Sprintf("linked=%t", linked), func(t *testing.T) {
					const answer = "Read the first guide (`guide-a-c0`) and the second guide (`guide-b-c0`)."
					const projected = "Read the first guide and the second guide."
					call := scriptedCall{"read", "get_chunks", hierarchyChunkArgs}
					reject := stubResponse{status: http.StatusBadRequest, body: `{"error":"tools unsupported"}`}
					replies := []stubResponse{toolCallsReply(call), contentReply(answer)}
					if plan {
						replies = []stubResponse{reject, contentReply(fmt.Sprintf(`{"tool_calls":[{"name":%q,"arguments":%s}]}`, call.name, call.args)), contentReply(answer)}
					}
					if stream && plan {
						replies = replies[:2]
					}
					stub := newLLMStub(t, replies...)
					if stream {
						if plan {
							stub.withStreamStatus(reject.status, reject.body)
						} else {
							stub.withStream(sseTool(0, call.id, call.name, call.args), sseFinish("tool_calls"), sseDone)
						}
						stub.withStream(sseContent(answer), sseFinish("stop"), sseDone)
					}
					cfg := enabledCfg(stub.srv.URL)
					cfg.Agent.Stream = stream
					s := NewServer(cfg, nil, nil)
					s.cfg.Agent.AskView = view
					store := &requestScopeStore{linked: linked}
					s.store = store

					if plan && view {
						var rr *httptest.ResponseRecorder
						if stream {
							rr = doReq(t, s.streamHandler(), http.MethodPost, "/v1/agent/ask", hierarchyQuestion, nil)
						} else {
							rr = postAsk(t, s.AskHandler(), hierarchyQuestion)
						}
						if !strings.Contains(rr.Body.String(), errAskViewToolsUnsupported.Error()) {
							t.Fatalf("expected tool rejection, got HTTP %d: %s", rr.Code, rr.Body)
						}
						return
					}
					var resp AskResponse
					switch {
					case stream:
						rr := doReq(t, s.streamHandler(), http.MethodPost, "/v1/agent/ask", hierarchyQuestion, nil)
						events := parseSSE(t, rr.Body.String())
						if rr.Code != http.StatusOK || len(events) < 5 || events[0] != (sseEvent{name: "comment", data: "connected"}) ||
							events[1].name != "status" || events[2].name != "tool" || events[len(events)-1].name != "done" {
							t.Fatalf("stream HTTP %d: %s", rr.Code, rr.Body)
						}
						if err := json.Unmarshal([]byte(events[len(events)-1].data), &resp); err != nil {
							t.Fatal(err)
						}
					case mode == "http":
						rr := postAsk(t, s.AskHandler(), hierarchyQuestion)
						if rr.Code != http.StatusOK {
							t.Fatalf("ask HTTP %d: %s", rr.Code, rr.Body)
						}
						if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
							t.Fatal(err)
						}
					default:
						var err error
						resp, err = s.Ask(t.Context(), AskRequest{Question: "What do the guides say?", Domain: "guides"})
						if err != nil {
							t.Fatal(err)
						}
					}
					stub.srv.Close()

					if resp.Answer != projected || len(resp.Evidence) != 1 {
						t.Fatalf("ask response = %+v", resp)
					}
					chunks := decodeAnswerToolResult[chunkread.Result](t, string(resp.Evidence[0].Result))
					wantCount := 0
					wantMissing := []string{"guide-a-c0", "guide-b-c0", "outside-c0"}
					if linked {
						wantCount, wantMissing = 2, wantMissing[2:]
					}
					if len(chunks.Chunks) != wantCount || !slices.Equal(chunks.Meta.Missing, wantMissing) {
						t.Errorf("chunk evidence = %+v, want %d chunks and missing %v", chunks, wantCount, wantMissing)
					}
					if linked && len(chunks.Chunks) == 2 && (chunks.Chunks[0].ID != "guide-a-c0" || chunks.Chunks[1].ID != "guide-b-c0") {
						t.Errorf("cited chunks = %+v", chunks.Chunks)
					}
					for _, chunk := range chunks.Chunks {
						if chunk.DocumentTitle != "Manual "+chunk.DocID {
							t.Errorf("owning title for %s = %q", chunk.ID, chunk.DocumentTitle)
						}
					}
					if !slices.Equal(store.resolved, []string{"guides"}) {
						t.Errorf("scope lookups = %v, want one lookup for guides", store.resolved)
					}

					prompts := 1
					if plan {
						prompts++
					}
					if stream && plan {
						prompts++
					}
					if len(stub.requestBodies) != prompts+1 {
						t.Fatalf("provider requests = %d, want %d", len(stub.requestBodies), prompts+1)
					}
					if plan {
						name := fmt.Sprintf("%s-provider-requests-linked-%t.golden.json", mode, linked)
						// Frame the planner and final turns as an array without re-encoding either body.
						turns := bytes.Join(stub.requestBodies[prompts-1:], []byte(",\n"))
						checkAskWireGolden(t, name, fmt.Appendf(nil, "[\n%s\n]\n", turns))
					}
					if !linked {
						noLinkRequests = stub.requestBodies[:prompts]
					}
					for i, raw := range stub.requestBodies[:prompts] {
						line := "Domain scope: guides."
						if linked {
							line = hierarchyLine
						}
						if !bytes.Contains(raw, []byte(line+" Answer tools enforce request scope; model arguments cannot widen it.")) {
							t.Errorf("provider request %d is missing scope line %q", i, line)
						}
						exact := bytes.Replace(raw, []byte(hierarchyLine), []byte("Domain scope: guides."), 1)
						if !bytes.Equal(exact, noLinkRequests[i]) {
							t.Errorf("provider request %d changed outside the scope line", i)
						}
					}
				})
			}
		})
	}
}

const (
	hierarchyResponseChunkA       = "0000000000000000000000000000000a-c0"
	hierarchyResponseChunkB       = "0000000000000000000000000000000b-c0"
	hierarchyResponseChunkOutside = "0000000000000000000000000000000c-c0"
	hierarchyResponseQuestion     = `{"input":"What do the guides say?","domain":"guides","include":["passages"]}`
)

func TestAnswerHierarchyKeepsScopeAfterRelink(t *testing.T) {
	stub := newLLMStub(t,
		toolCallReply("read", "get_chunks", fmt.Sprintf(`{"ids":[%q,%q,%q],"with_products":false}`,
			hierarchyResponseChunkA, hierarchyResponseChunkB, hierarchyResponseChunkOutside)),
		contentReply("Guide A [["+hierarchyResponseChunkA+"]] and Guide B [["+hierarchyResponseChunkB+"]]. Outside [["+hierarchyResponseChunkOutside+"]]."),
	)
	cfg := enabledCfg(stub.srv.URL)
	cfg.Agent.AnswerEnabled = true
	s := NewServer(cfg, nil, nil)
	store := &requestScopeStore{linked: true, relinkOnCards: true}
	s.store = store
	rr := postResponse(s, hierarchyResponseQuestion)
	expectAnswerHTTP(t, rr, http.StatusOK, "", "")
	stub.srv.Close()

	var resp responseResult
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.Domain != "guides" || len(resp.Passages) != 2 {
		t.Fatalf("structured answer = %s", rr.Body)
	}
	for i, p := range resp.Passages {
		domain := []string{"guide-a", "guide-b"}[i]
		if p.ChunkID != fmt.Sprintf("%032x-c0", 10+i) || p.DocumentID != domain || p.DocumentTitle != "Guide "+domain {
			t.Errorf("passage %d = %+v", i, p)
		}
	}
	if store.linked || !slices.Equal(store.resolved, []string{"guides"}) ||
		!slices.Equal(store.hydrationScope.Domains, []string{"guide-a", "guide-b", "guides"}) {
		t.Errorf("links after cards = %t, lookups = %v, hydration scope = %+v", store.linked, store.resolved, store.hydrationScope)
	}
	if !bytes.Contains(stub.requestBodies[0], []byte(hierarchyLine)) {
		t.Errorf("structured answer prompt is missing %q", hierarchyLine)
	}
}

func TestRequestScopeLookupFailureBeforeProvider(t *testing.T) {
	forAskViews(t, testRequestScopeLookupFailureBeforeProvider)
}

func testRequestScopeLookupFailureBeforeProvider(t *testing.T, view bool) {
	for _, tc := range []struct {
		name                string
		err                 error
		status              int
		askKind, answerKind string
	}{
		{"read error", errors.New("fixture graph read failed"), 502, "agent_error", "hydration_error"},
		{"read timeout", graph.ErrQueryTimeout, 504, "agent_timeout", "agent_timeout"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stub := newLLMStub(t, contentReply("Unexpected provider call"))
			cfg := enabledCfg(stub.srv.URL)
			cfg.Agent.AnswerEnabled = true
			s := NewServer(cfg, nil, nil)
			s.cfg.Agent.AskView = view
			store := &requestScopeStore{resolveErr: tc.err}
			s.store = store
			expectAnswerHTTP(t, postAsk(t, s.AskHandler(), hierarchyQuestion), tc.status, tc.askKind, "")
			rr := doReq(t, s.streamHandler(), http.MethodPost, "/v1/agent/ask", hierarchyQuestion, nil)
			expectAnswerHTTP(t, rr, tc.status, tc.askKind, "")
			expectAnswerHTTP(t, postResponse(s, hierarchyResponseQuestion), tc.status, tc.answerKind, "")
			if _, err := s.AskWithProgress(t.Context(), AskRequest{Question: "What do the guides say?", Domain: "guides"}, nil); err == nil {
				t.Error("in-process ask passed scope lookup failure")
			}
			stub.srv.Close()
			if len(stub.requests) != 0 || !slices.Equal(store.resolved, []string{"guides", "guides", "guides", "guides"}) {
				t.Errorf("provider calls = %d, scope lookups = %v", len(stub.requests), store.resolved)
			}
		})
	}
}

func TestRequestScopeDeadlineBeforeProvider(t *testing.T) {
	forAskViews(t, testRequestScopeDeadlineBeforeProvider)
}

func testRequestScopeDeadlineBeforeProvider(t *testing.T, view bool) {
	stub := newLLMStub(t, contentReply("Unexpected provider call"))
	cfg := enabledCfg(stub.srv.URL)
	cfg.Agent.AnswerEnabled = true
	s := NewServer(cfg, nil, nil)
	s.cfg.Agent.AskView = view
	s.timeout = 20 * time.Millisecond
	s.store = &requestScopeStore{beforeResolve: func(ctx context.Context) { <-ctx.Done() }}
	for _, tc := range []struct {
		name    string
		handler http.Handler
	}{
		{"ask", s.AskHandler()},
		{"stream", s.streamHandler()},
		{"responses", s.ResponsesHandler()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := hierarchyQuestion
			if tc.name == "responses" {
				body = hierarchyResponseQuestion
			}
			rr := doReq(t, tc.handler, http.MethodPost, "/", body, nil)
			expectAnswerHTTP(t, rr, http.StatusGatewayTimeout, "agent_timeout", "")
			if got := rr.Header().Get("Content-Type"); got != "application/json" || rr.Flushed {
				t.Fatalf("content type = %q, flushed = %t", got, rr.Flushed)
			}
		})
	}
	stub.srv.Close()
	if len(stub.requests) != 0 {
		t.Errorf("provider calls after deadline = %d", len(stub.requests))
	}
}

func TestEvalAgentLinkedParentStaysExact(t *testing.T) {
	for _, mode := range []string{"ask", "stream", "responses"} {
		t.Run(mode, func(t *testing.T) {
			stub := newLLMStub(t,
				toolCallReply("read", "get_chunks", hierarchyChunkArgs),
				contentReply("I could not find a passage."),
			)
			cfg := enabledCfg(stub.srv.URL)
			cfg.Agent.AnswerEnabled = true
			s := NewServer(cfg, nil, nil)
			store := &requestScopeStore{linked: true}
			s.store = store
			ctx := WithEvalExactScope(t.Context())
			r := httptest.NewRequestWithContext(ctx, http.MethodPost, "/", strings.NewReader(hierarchyQuestion))
			rr := httptest.NewRecorder()
			switch mode {
			case "ask":
				if _, err := s.Ask(ctx, AskRequest{Question: "What do the guides say?", Domain: "guides"}); err != nil {
					t.Fatal(err)
				}
			case "stream":
				s.streamHandler().ServeHTTP(rr, r)
				events := parseSSE(t, rr.Body.String())
				if rr.Code != http.StatusOK || len(events) == 0 || events[len(events)-1].name != "done" {
					t.Fatalf("stream HTTP %d: %s", rr.Code, rr.Body)
				}
			case "responses":
				r := httptest.NewRequestWithContext(ctx, http.MethodPost, responseTestPath, strings.NewReader(hierarchyResponseQuestion))
				s.ResponsesHandler().ServeHTTP(rr, r)
				expectAnswerHTTP(t, rr, http.StatusOK, "", "")
			}
			stub.srv.Close()
			if len(store.resolved) != 0 {
				t.Errorf("eval scope lookups = %v, want none", store.resolved)
			}
			if len(stub.requestBodies) != 2 || !bytes.Contains(stub.requestBodies[0], []byte("Domain scope: guides.")) {
				t.Fatal("provider did not receive the exact-domain prompt and tool follow-up")
			}
		})
	}
}

type scopeProductStore struct {
	graphStore
	lookup graph.ProductLookup
	search graph.ProductSearchRequest
}

func (s *scopeProductStore) GetProductWithMentions(_ context.Context, lookup graph.ProductLookup) (graph.ProductDetailWithMentions, graph.ProductMentionRead, error) {
	s.lookup = lookup
	return graph.ProductDetailWithMentions{}, graph.ProductMentionRead{}, nil
}

func (s *scopeProductStore) FindProductsBudget(_ context.Context, req graph.ProductSearchRequest, _ int) (graph.ProductSearchResult, error) {
	s.search = req
	return graph.ProductSearchResult{}, nil
}

func (*scopeProductStore) ListProductFeatures(context.Context) (graph.ProductFeatures, error) {
	return graph.ProductFeatures{Features: []graph.ProductFeatureListing{
		{ProductFeature: graph.ProductFeature{ID: "root-feature"}, Keys: []graph.ProductFeatureKey{{Store: "root-store", Released: true}}},
		{ProductFeature: graph.ProductFeature{ID: "child-feature"}, Keys: []graph.ProductFeatureKey{{Store: "child-store", Released: true}}},
	}}, nil
}

func (*scopeProductStore) ListProductStores(context.Context) (graph.ProductStores, error) {
	return graph.ProductStores{Stores: []graph.ProductStoreSummary{
		{ProductStoreWatermark: graph.ProductStoreWatermark{Store: "root-store", Domain: "guides"}},
		{ProductStoreWatermark: graph.ProductStoreWatermark{Store: "child-store", Domain: "guide-a"}},
	}}, nil
}

func TestHierarchyProductToolsUseExactDomains(t *testing.T) {
	scope := graph.Scope{Root: "guides", Domains: []string{"guide-a", "guide-b", "guides"}}
	for _, tc := range []struct {
		name         string
		scope        graph.Scope
		args         string
		domain, seed string
		rejected     bool
	}{
		{"omitted", scope, `{}`, "guides", "guides", false},
		{"member", scope, `{"domain":"guide-b"}`, "guide-b", "guide-b", false},
		{"outside", scope, `{"domain":"outside"}`, "", "", true},
		{"all with argument", graph.Scope{}, `{"domain":"guide-b"}`, "guide-b", "", false},
		{"all without argument", graph.Scope{}, `{}`, "", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := &scopeProductStore{}
			s, _ := newAnswerTestServer(t, store, 2)
			ctx := withScope(t.Context(), tc.scope)
			for _, tool := range []string{"get_product", "find_products"} {
				_, err := s.execTool(ctx, tool, json.RawMessage(tc.args))
				if tc.rejected {
					if err == nil || err.Error() != "domain outside the request scope" {
						t.Errorf("%s error = %v", tool, err)
					}
				} else if err != nil {
					t.Errorf("%s error = %v", tool, err)
				}
			}
			if store.lookup.Domain != tc.domain || store.lookup.SeedDomain != tc.seed || store.search.Domain != tc.domain {
				t.Errorf("product lookup = %+v, search = %+v, want domain %q and seed %q", store.lookup, store.search, tc.domain, tc.seed)
			}
		})
	}
	s, _ := newAnswerTestServer(t, &scopeProductStore{}, 2)
	out, err := s.execTool(withScope(t.Context(), scope), "list_features", nil)
	if err != nil {
		t.Fatal(err)
	}
	features := out.(productFeaturesOut).Features
	if len(features) != 1 || features[0].ID != "root-feature" {
		t.Errorf("features = %+v, want only root-feature", features)
	}
}

func (*requestScopeStore) Document(_ context.Context, id string) (*graph.Document, error) {
	return &graph.Document{ID: id, Domain: id}, nil
}

func TestHierarchyStatusUsesMembership(t *testing.T) {
	parent := graph.Scope{Root: "guides", Domains: []string{"guide-a", "guide-b", "guides"}}
	s, _ := newAnswerTestServer(t, &requestScopeStore{}, 2)
	for _, tc := range []struct {
		scope graph.Scope
		id    string
		found bool
	}{
		{parent, "guides", true},
		{parent, "guide-a", true},
		{parent, "outside", false},
		{graph.Exact("guide-a"), "guide-b", false},
		{graph.Scope{}, "guide-b", true},
	} {
		ctx := withScope(t.Context(), tc.scope)
		out, err := s.execTool(ctx, "status", json.RawMessage(fmt.Sprintf(`{"document_id":%q}`, tc.id)))
		if !tc.found {
			if !errors.Is(err, graph.ErrNotFound) {
				t.Errorf("status in %v for %s: %v, want not found", tc.scope, tc.id, err)
			}
		} else if err != nil || out.(documentsOut).Documents[0].ID != tc.id {
			t.Errorf("status in %v for %s: %v, %v", tc.scope, tc.id, out, err)
		}
	}
}
