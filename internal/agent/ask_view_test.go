package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/alessiosavi/go-knowledge-graph/internal/chunkread"
	"github.com/alessiosavi/go-knowledge-graph/internal/graph"
)

func forAskViews(t *testing.T, run func(*testing.T, bool)) {
	t.Helper()
	t.Run("legacy", func(t *testing.T) { run(t, false) })
	t.Run("structured", func(t *testing.T) { run(t, true) })
}

const (
	viewDocA     = "aaaa0000aaaa0000aaaa0000aaaa0000"
	viewDocB     = "bbbb0000bbbb0000bbbb0000bbbb0000"
	viewDocC     = "cccc0000cccc0000cccc0000cccc0000"
	viewTitle    = `Guide "A" [quick] *start* #1`
	viewGet      = `{"ids":["` + viewDocA + `-c0","` + viewDocA + `-c1","` + viewDocB + `-c0","` + viewDocC + `-c0"],"with_products":false}`
	viewAnswer   = "Read the guide[[" + viewDocA + "-c0]] and the notes[[" + viewDocA + "-c1]].\n\n---\n\nSee also notes [[" + viewDocB + "-c0]] and the appendix[[" + viewDocC + "-c0]]."
	viewRendered = "Read the guide [Guide \"A\" \\[quick\\] \\*start\\* \\#1] and the notes.\n\n---\n\nSee also notes [Notes] and the appendix."
)

type askViewFixtureStore struct {
	*answerHTTPStore
	budgetEdge bool
}

func (s askViewFixtureStore) ChunkNeighbourhood(_ context.Context, id string, _ int) (graph.Chunk, []graph.Chunk, error) {
	doc, _, _ := strings.Cut(id, "-")
	titles := map[string]string{viewDocA: viewTitle, viewDocB: "Notes"}
	if s.budgetEdge {
		return graph.Chunk{ID: id, DocID: doc, Domain: answerTestDomain,
			DocumentTitle: strings.Repeat("<", graph.ChunkDocumentTitleCap),
			Text:          strings.Repeat("x", chunkread.ChunkTextCap)}, nil, nil
	}
	return graph.Chunk{ID: id, DocID: doc, Domain: answerTestDomain, DocumentTitle: titles[doc], Text: "Sample passage."}, nil, nil
}

func newAskViewFixture(t *testing.T, steps int, replies ...stubResponse) (*Server, *llmStub, *answerHTTPStore) {
	t.Helper()
	store := answerJourneyStore()
	s, stub := newAnswerHTTPServer(t, store, steps, replies...)
	s.store = askViewFixtureStore{answerHTTPStore: store}
	return s, stub, store
}

func TestAskViewTextAndEvidence(t *testing.T) {
	for _, tc := range []struct {
		name, answer, rendered string
	}{
		{"titles", viewAnswer, viewRendered},
		{"keyword", "NONE", "NONE"},
		{"keyword punctuation", "None.", "None."},
		{"keyword cited", "NONE [[" + viewDocA + "-c0]]", "NONE"},
		{"product marker", "The item [[fixture.invalid:lamp]] fits.", "The item fits."},
		{"grouped passages", "Read both[[" + viewDocA + "-c0, " + viewDocB + "-c0]].",
			"Read both [Guide \"A\" \\[quick\\] \\*start\\* \\#1] [Notes]."},
		{"JSON", `{"answer":"The guide[[` + viewDocA + `-c0]]"}`, `{"answer":"The guide"}`},
		{"code", "~~~\nexample[[" + viewDocA + "-c0]]\n~~~\n\nRead this[[" + viewDocA + "-c1]].", "~~~\nexample\n~~~\n\nRead this [Guide \"A\" \\[quick\\] \\*start\\* \\#1]."},
		{"id", "The guide (" + viewDocA + "-c0) explains this.", "The guide explains this."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _, store := newAskViewFixture(t, 3,
				toolCallsReply(scriptedCall{"read", "get_chunks", viewGet}, scriptedCall{"skip", "cypher", `{}`}),
				contentReply(tc.answer))
			s.cfg.Agent.AskView = true
			store.readCards = func(context.Context) error { return errors.New("unexpected card hydration") }
			store.readDocs = func(context.Context) error { return errors.New("unexpected passage hydration") }
			// Omitting the domain exercises unrestricted passage reads.
			rr := postAsk(t, s.AskHandler(), `{"question":"Read the manuals"}`)
			var got AskResponse
			if rr.Code != 200 || json.Unmarshal(rr.Body.Bytes(), &got) != nil {
				t.Fatalf("ask HTTP %d: %s", rr.Code, rr.Body)
			}
			if got.Answer != tc.rendered || got.AnswerHTML == "" || strings.Contains(got.AnswerHTML, viewDocA) {
				t.Errorf("answer = %q, HTML = %q, want %q", got.Answer, got.AnswerHTML, tc.rendered)
			}
			if len(got.Evidence) != 2 || got.Evidence[0].Label != "Reading passages" ||
				got.Evidence[1].Tool != "cypher" || got.Evidence[1].Label != "Skipped (limit reached)" {
				t.Fatalf("tool evidence = %+v", got.Evidence)
			}
			item := got.Evidence[0]
			if item.Tool != "get_chunks" || string(item.Arguments) != viewGet {
				t.Errorf("tool or arguments changed: %+v", item)
			}
			result := decodeAnswerToolResult[chunkread.Result](t, string(item.Result))
			if len(result.Chunks) != 4 || result.Chunks[0].DocID != viewDocA || result.Chunks[0].DocumentTitle != viewTitle {
				t.Errorf("chunk evidence = %+v", result.Chunks)
			}
		})
	}
}

func TestAskViewStructuredProviderParity(t *testing.T) {
	for _, mode := range []string{"append", "replace", "budget edge"} {
		t.Run(mode, func(t *testing.T) {
			provider := func(ask bool) [][]byte {
				s, stub, _ := newAskViewFixture(t, 1, toolCallReply("read", "get_chunks", viewGet), contentReply("Read the manual."))
				s.cfg.Agent.AskView = ask
				body := fmt.Sprintf(`{"domain":%q,"instructions":"Use short sentences.","instructions_mode":%q,`, answerTestDomain, mode)
				if mode == "budget edge" {
					store := s.store.(askViewFixtureStore)
					store.budgetEdge = true
					s.store = store
					body = fmt.Sprintf(`{"domain":%q,`, answerTestDomain)
				}
				if ask {
					rr := postAsk(t, s.AskHandler(), body+`"question":"Read the manual"}`)
					if rr.Code != 200 {
						t.Fatalf("ask HTTP %d: %s", rr.Code, rr.Body)
					}
				} else {
					rr := doReq(t, s.ResponsesHandler(), http.MethodPost, "/v1/agent/responses", body+`"input":"Read the manual","store":false}`, nil)
					if rr.Code != http.StatusOK {
						t.Fatalf("responses HTTP %d: %s", rr.Code, rr.Body)
					}
				}
				stub.srv.Close()
				return stub.requestBodies
			}
			ask, response := provider(true), provider(false)
			if len(ask) != 2 || len(response) != 2 {
				t.Fatalf("expected two turns per route, got ask=%d, responses=%d", len(ask), len(response))
			}
			block := regexp.MustCompile(`caller_instructions nonce=\\"([a-f0-9]{16})\\"`)
			withoutNonce := func(raw []byte) []byte {
				if match := block.FindSubmatch(raw); len(match) == 2 {
					return bytes.ReplaceAll(raw, match[1], []byte("fixture-nonce"))
				}
				if mode != "budget edge" {
					t.Fatal("provider request did not contain a caller-instruction nonce")
				}
				return raw
			}
			if !slices.EqualFunc(ask, response, func(a, b []byte) bool {
				return bytes.Equal(withoutNonce(a), withoutNonce(b))
			}) {
				t.Fatal("provider requests differ from /responses after normalizing caller-instruction nonces")
			}
			if bytes.Contains(ask[1], []byte("document_title")) || bytes.Contains(ask[1], []byte("quick")) {
				t.Error("document title leaked into model tool result")
			}
		})
	}
}

func TestAskViewSplitStreamCitation(t *testing.T) {
	for _, path := range []string{"/v1/agent/ask", "/v1/agent/ask/stream"} {
		t.Run(path, func(t *testing.T) {
			s, stub, _ := newAskViewFixture(t, 3)
			s.cfg.Agent.AskView, s.cfg.Agent.Stream = true, true
			stub.withStream(sseTool(0, "read", "get_chunks", viewGet), sseFinish("tool_calls"), sseDone).
				withStream(sseContent("Read it[["+viewDocA[:9]), sseContent(viewDocA[9:]+"-c0]]."), sseFinish("stop"), sseDone)
			handler := s.AskHandler()
			if strings.HasSuffix(path, "/stream") {
				handler = s.StreamHandler()
			}
			rr := doReq(t, handler, http.MethodPost, path, `{"question":"Read it"}`, map[string]string{"Accept": "text/event-stream"})
			events := parseSSE(t, rr.Body.String())
			if path == "/v1/agent/ask" && len(events) > 0 && events[0] == (sseEvent{name: "comment", data: "connected"}) {
				events = events[1:]
			}
			if len(events) != 4 || events[1].name != "tool" || !strings.Contains(events[1].data, viewDocA) ||
				!strings.Contains(events[1].data, "Reading passages") || events[2].name != "delta" || events[3].name != "done" {
				t.Fatalf("unexpected stream: %s", rr.Body)
			}
			var delta struct{ Text string }
			var done AskResponse
			if json.Unmarshal([]byte(events[2].data), &delta) != nil || json.Unmarshal([]byte(events[3].data), &done) != nil ||
				delta.Text != done.Answer || !strings.HasPrefix(done.Answer, "Read it [Guide") ||
				strings.Contains(done.Answer+done.AnswerHTML, viewDocA) || len(done.Evidence) != 1 ||
				!bytes.Contains(done.Evidence[0].Result, []byte(viewDocA)) {
				t.Fatalf("unexpected delta or done: %v", events)
			}
		})
	}
}

func TestAskViewErrorContract(t *testing.T) {
	for _, tc := range []struct {
		status int
		text   string
	}{
		{http.StatusBadRequest, "the AI provider does not accept tool calls"},
		{http.StatusServiceUnavailable, "503"},
	} {
		for _, path := range []string{"json", "negotiated", "deprecated"} {
			t.Run(fmt.Sprintf("%d/%s", tc.status, path), func(t *testing.T) {
				s, stub, _ := newAskViewFixture(t, 3, stubResponse{status: tc.status})
				s.cfg.Agent.AskView = true
				accept, endpoint, handler := "application/json", "/v1/agent/ask", s.AskHandler()
				if path != "json" {
					accept = "text/event-stream"
				}
				if path == "deprecated" {
					endpoint, handler = endpoint+"/stream", s.StreamHandler()
				}
				rr := doReq(t, handler, http.MethodPost, endpoint, `{"question":"Read it"}`, map[string]string{"Accept": accept})
				wantStatus := http.StatusBadGateway
				if path != "json" {
					wantStatus = http.StatusOK
				}
				if rr.Code != wantStatus || !strings.Contains(rr.Body.String(), "agent_error") || !strings.Contains(rr.Body.String(), tc.text) {
					t.Fatalf("HTTP %d: %s", rr.Code, rr.Body)
				}
				stub.srv.Close()
				if len(stub.requestBodies) != 1 {
					t.Fatalf("provider attempts = %d, want 1", len(stub.requestBodies))
				}
			})
		}
	}
}

func TestAskViewTradeTerm(t *testing.T) {
	phrase := termJourneyPhrase + " drive"
	answer := "Bench drive [[" + lampA + "]] fits. See the drive guide[[" + termJourneyChunkA + "]]."
	forAskViews(t, func(t *testing.T, view bool) {
		s, _, sim, startup := newTermStepServer(t, contentReply(answer))
		s.SetVocabulary(startup)
		if !view {
			body := checkResponse(t, termPost(s, t.Context(), map[string]any{"input": phrase, "store": false, "include": []string{"passages"}}))
			if !bytes.Contains(body["products"], []byte(lampA)) ||
				!bytes.Contains(body["passages"], []byte(termJourneyChunkA)) ||
				!bytes.Contains(body["passages"], []byte("Lamp A manual")) {
				t.Fatalf("structured reply lost the expected product or passage: %s / %s", body["products"], body["passages"])
			}
			return
		}
		s.cfg.Agent.AskView = true
		rr := postAsk(t, s.AskHandler(), fmt.Sprintf(`{"question":%q,"domain":%q}`, phrase, answerTestDomain))
		var got AskResponse
		if rr.Code != 200 || json.Unmarshal(rr.Body.Bytes(), &got) != nil || !strings.HasPrefix(got.Answer, "Bench drive fits.") ||
			strings.Contains(got.Answer+got.AnswerHTML, lampA) || strings.Contains(got.Answer+got.AnswerHTML, termJourneyChunkA) ||
			!strings.Contains(got.Answer, "[Lamp A manual]") ||
			len(got.Evidence) < 2 || got.Evidence[0].Tool != "get_chunks" || got.Evidence[1].Tool != "get_product" ||
			!bytes.Contains(got.Evidence[1].Result, []byte(lampA)) || sim.documentReads != 0 {
			t.Fatalf("unexpected term reply HTTP %d: %s", rr.Code, rr.Body)
		}
	})
}

func TestAskViewSearchTitle(t *testing.T) {
	s, _, store := newAskViewFixture(t, 3,
		toolCallReply("find", "search", `{"query":"sample guide","kind":"chunk"}`),
		contentReply("The guide explains it[["+viewDocA+"-c0]]."))
	s.cfg.Agent.AskView = true
	store.chunks = []graph.ChunkSearchRow{{
		ID: viewDocA + "-c0", DocID: viewDocA, Domain: answerTestDomain,
		Title: "Sample guide", Text: "Sample passage.",
	}}
	rr := postAsk(t, s.AskHandler(), `{"question":"Read the guide","domain":"catalog"}`)
	var got AskResponse
	if rr.Code != 200 || json.Unmarshal(rr.Body.Bytes(), &got) != nil ||
		got.Answer != "The guide explains it [Sample guide]." || len(got.Evidence) != 1 ||
		store.documentReads != 0 {
		t.Fatalf("unexpected search answer HTTP %d: %s", rr.Code, rr.Body)
	}
}

func TestAskViewUnknownDomain(t *testing.T) {
	forAskViews(t, func(t *testing.T, view bool) {
		s, _, _ := newAskViewFixture(t, 3, contentReply("No passages matched."))
		s.cfg.Agent.AskView = view
		req := `{"question":"Read the guide","domain":"unlisted"}`
		rr := postAsk(t, s.AskHandler(), req)
		if rr.Code != 200 || !strings.Contains(rr.Body.String(), "No passages matched.") {
			t.Fatalf("unknown domain HTTP %d: %s", rr.Code, rr.Body)
		}
		if rr := postAnswer(t, s, req); rr.Code != 400 {
			t.Fatalf("answer accepted an unknown domain: HTTP %d", rr.Code)
		}
	})
}
