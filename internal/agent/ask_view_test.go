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
	viewRendered = "Read the guide [Guide \"A\" \\[quick\\] \\*start\\* #1] and the notes.\n\n---\n\nSee also notes [Notes] and the appendix."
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
		{"keyword cited with unresolved marker", "NONE [[chunk]]\n[[" + viewDocA + "-c0]]", "NONE"},
		{"keyword cited before punctuation", "NONE[[" + viewDocA + "-c0]]:", "NONE:"},
		{"keyword cited with code", "NONE [[" + viewDocA + "-c0]] `[[" + viewDocA + "-c0]]`", "NONE"},
		{"product marker", "The item [[fixture.invalid:lamp]] fits.", "The item fits."},
		{"grouped passages", "Read both[[" + viewDocA + "-c0, " + viewDocB + "-c0]].",
			"Read both [Guide \"A\" \\[quick\\] \\*start\\* #1] [Notes]."},
		{"JSON", `{"answer":"The guide[[` + viewDocA + `-c0]]"}`, `{"answer":"The guide"}`},
		{"code", "~~~\nexample[[" + viewDocA + "-c0]]\n~~~\n\nRead this[[" + viewDocA + "-c1]].", "~~~\nexample\n~~~\n\nRead this [Guide \"A\" \\[quick\\] \\*start\\* #1]."},
		{"citation-only code", "Read the manual `[[" + viewDocA + "-c0]]` for more.", "Read the manual for more."},
		{"bare ID in inline code", "Read the manual `` " + viewDocA + "-c0 `` for more.", "Read the manual for more."},
		{"bare ID in fenced code", "Example:\n\n~~~\n" + viewDocA + "-c0\n~~~", "Example:\n\n~~~\n" + viewDocA + "-c0\n~~~"},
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
			if got.Answer != tc.rendered || got.AnswerHTML == "" ||
				strings.Contains(got.AnswerHTML, viewDocA) != strings.Contains(tc.rendered, viewDocA) {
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
				body := fmt.Sprintf(`{"domain":%q,"instructions":"Use short sentences.","instructions_mode":%q,"context":{"product_ids":[%q],"history":[{"role":"user","text":"Earlier request"}]},`, answerTestDomain, mode, lampA)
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
			if mode != "budget edge" {
				for turn, raw := range ask {
					if !bytes.Contains(raw, []byte("Earlier request")) || !bytes.Contains(raw, []byte(lampA)) {
						t.Errorf("turn %d did not receive history and products", turn+1)
					}
				}
				var final chatRequest
				if err := json.Unmarshal(ask[1], &final); err != nil || len(final.Tools) != 0 {
					t.Fatalf("second request was not a tools-less final turn: %v", err)
				}
			}
			if bytes.Contains(ask[1], []byte("document_title")) || bytes.Contains(ask[1], []byte("quick")) {
				t.Error("document title leaked into model tool result")
			}
		})
	}
}

func TestAskViewSplitStreamCitation(t *testing.T) {
	s, stub, _ := newAskViewFixture(t, 3)
	s.cfg.Agent.AskView, s.cfg.Agent.Stream = true, true
	stub.withStream(sseTool(0, "read", "get_chunks", viewGet), sseFinish("tool_calls"), sseDone).
		withStream(sseContent("Read it[["+viewDocA[:9]), sseContent(viewDocA[9:]+"-c0]] [[chunk]]."), sseFinish("stop"), sseDone)
	rr := doReq(t, s.AskHandler(), http.MethodPost, "/v1/agent/ask", `{"question":"Read it"}`, map[string]string{"Accept": "text/event-stream"})
	events := parseSSE(t, rr.Body.String())
	if len(events) > 0 && events[0] == (sseEvent{name: "comment", data: "connected"}) {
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
		strings.Contains(done.Answer+done.AnswerHTML, viewDocA) || strings.Contains(done.Answer+done.AnswerHTML, "[[chunk]]") || len(done.Evidence) != 1 ||
		!bytes.Contains(done.Evidence[0].Result, []byte(viewDocA)) {
		t.Fatalf("unexpected delta or done: %v", events)
	}
}

func TestAskViewPastCitation(t *testing.T) {
	const input = `{"question":"Is the course still ahead?","domain":"catalog"}`
	const want = "The course is over."
	// The middle of the marker falls between two provider chunks.
	const first, second = "The course is over [[!pa", "st: " + lampA + "]]."
	for _, view := range []string{"text", "stream"} {
		t.Run(view, func(t *testing.T) {
			const open = `{"id":"a"}`
			s, stub := newAnswerHTTPServer(t, answerJourneyStore(), 3)
			s.cfg.Agent.AskView = true
			if view == "text" {
				stub.script = []stubResponse{toolCallReply("read", "get_product", open), contentReply(first + second)}
				rr := postAsk(t, s.AskHandler(), input)
				var reply AskResponse
				if rr.Code != http.StatusOK || json.Unmarshal(rr.Body.Bytes(), &reply) != nil || reply.Answer != want || strings.Contains(reply.AnswerHTML, "!past:") {
					t.Fatalf("unexpected text reply: %s", rr.Body)
				}
				return
			}
			s.cfg.Agent.Stream = true
			stub.withStream(sseTool(0, "read", "get_product", open), sseFinish("tool_calls"), sseDone).
				withStream(sseContent(first), sseContent(second), sseFinish("stop"), sseDone)
			rr := doReq(t, s.AskHandler(), http.MethodPost, "/v1/agent/ask", input, map[string]string{"Accept": "text/event-stream"})
			var delta strings.Builder
			var done AskResponse
			for _, event := range parseSSE(t, rr.Body.String()) {
				switch event.name {
				case "delta":
					var value struct{ Text string }
					if err := json.Unmarshal([]byte(event.data), &value); err != nil {
						t.Fatal(err)
					}
					delta.WriteString(value.Text)
				case "done":
					if err := json.Unmarshal([]byte(event.data), &done); err != nil {
						t.Fatal(err)
					}
				}
			}
			if delta.String() != want || done.Answer != want || strings.Contains(done.AnswerHTML, "!past:") {
				t.Fatalf("unexpected stream: %s", rr.Body)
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
		for _, path := range []string{"json", "negotiated"} {
			t.Run(fmt.Sprintf("%d/%s", tc.status, path), func(t *testing.T) {
				s, stub, _ := newAskViewFixture(t, 3, stubResponse{status: tc.status})
				s.cfg.Agent.AskView = true
				accept, endpoint, handler := "application/json", "/v1/agent/ask", s.AskHandler()
				if path != "json" {
					accept = "text/event-stream"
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

func TestAskViewTradeTermProgress(t *testing.T) {
	s, _, _, startup := newTermStepServer(t,
		toolCallReply("read", "get_chunks", viewGet),
		contentReply("Bench drive [["+lampA+"]] fits."))
	s.cfg.Agent.AskView = true
	s.SetVocabulary(startup)
	var seen []string
	resp, err := s.AskWithProgress(t.Context(), AskRequest{Question: termJourneyPhrase + " drive", Domain: answerTestDomain},
		func(_ context.Context, step int, tool string) {
			seen = append(seen, fmt.Sprintf("%d:%s", step, tool))
		})
	if err != nil || resp.Answer != "Bench drive fits." || !slices.Equal(seen, []string{"1:get_chunks", "2:get_chunks"}) {
		t.Fatalf("term reply=%q, progress=%v, error=%v", resp.Answer, seen, err)
	}
}

func TestAskContextTradeTermFollowUp(t *testing.T) {
	const followUp = "I mean the drive"
	answer := "Bench drive [[" + lampA + "]] fits. See the drive guide[[" + termJourneyChunkA + "]]."
	forAskViews(t, func(t *testing.T, view bool) {
		s, _, sim, startup := newTermStepServer(t, contentReply(termJourneyAskBack), contentReply(answer))
		s.SetVocabulary(startup)
		first := checkResponse(t, termPost(s, t.Context(), map[string]any{
			"input": termJourneyPhrase, "store": false,
		}))
		var clarification string
		if err := json.Unmarshal(first["output_text"], &clarification); err != nil || clarification != termJourneyAskBack {
			t.Fatalf("structured reply did not ask for clarification: %s (%v)", first["output_text"], err)
		}
		history := AnswerContext{History: []HistoryTurn{
			{Role: "user", Text: termJourneyPhrase},
			{Role: "assistant", Text: clarification},
		}}
		if !view {
			out := checkResponse(t, termPost(s, t.Context(), map[string]any{
				"input": followUp, "context": history, "store": false,
			}))
			assertTermCards(t, out, []string{lampA})
			passages := termResponsePassages(t, out)
			if len(passages) != 1 || passages[0].ChunkID != termJourneyChunkA {
				t.Fatalf("structured follow-up evidence = %+v", passages)
			}
			return
		}

		s.cfg.Agent.AskView = true
		body, err := json.Marshal(map[string]any{"question": followUp, "domain": answerTestDomain, "context": history})
		if err != nil {
			t.Fatal(err)
		}
		rr := postAsk(t, s.AskHandler(), string(body))
		var got AskResponse
		if rr.Code != 200 || json.Unmarshal(rr.Body.Bytes(), &got) != nil ||
			!strings.Contains(got.Answer, "[Lamp A manual]") || len(got.Evidence) < 2 ||
			got.Evidence[0].Tool != "get_chunks" || !bytes.Contains(got.Evidence[0].Result, []byte(termJourneyChunkA)) ||
			got.Evidence[1].Tool != "get_product" || !bytes.Contains(got.Evidence[1].Result, []byte(lampA)) ||
			sim.query != followUp+" geared drive" {
			t.Fatalf("unexpected follow-up query %q or HTTP %d: %s", sim.query, rr.Code, rr.Body)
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
		if rr := postResponse(s, `{"input":"Read the guide","domain":"unlisted"}`); rr.Code != 400 {
			t.Fatalf("answer accepted an unknown domain: HTTP %d", rr.Code)
		}
	})
}

func TestAskViewStoreLookupFailure(t *testing.T) {
	for _, tc := range []struct {
		name   string
		err    error
		status int
		want   string
	}{
		{"outage", errors.New("simulated domain store outage"), http.StatusOK, "Answer from the caller instructions."},
		{"timeout", graph.ErrQueryTimeout, http.StatusGatewayTimeout, "agent_timeout"},
		{"cancellation", context.Canceled, http.StatusBadGateway, "context canceled"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, stub, store := newAskViewFixture(t, 3, contentReply("Answer from the caller instructions."))
			s.cfg.Agent.AskView = true
			store.domains = func(context.Context, string) (bool, []string, error) {
				return false, nil, tc.err
			}
			rr := postAsk(t, s.AskHandler(), fmt.Sprintf(`{"domain":%q,"question":"Read the manuals"}`, answerTestDomain))
			if rr.Code != tc.status || !strings.Contains(rr.Body.String(), tc.want) {
				t.Errorf("HTTP %d: %s", rr.Code, rr.Body)
			}
			stub.srv.Close()
			if tc.status != http.StatusOK && len(stub.requestBodies) != 0 {
				t.Errorf("provider called after terminal lookup error")
			}
		})
	}
	t.Run("without product links or term evidence", func(t *testing.T) {
		s, _, store, startup := newTermStepServer(t,
			toolCallReply("read", "get_chunks", fmt.Sprintf(`{"ids":[%q]}`, termJourneyChunkA)),
			contentReply("Read the manual."))
		s.cfg.Agent.AskView = true
		s.SetVocabulary(startup)
		store.domains = func(context.Context, string) (bool, []string, error) {
			return false, nil, errors.New("simulated domain store outage")
		}
		rr := postAsk(t, s.AskHandler(), fmt.Sprintf(`{"domain":%q,"question":%q}`, answerTestDomain, termJourneyPhrase+" drive"))
		var got AskResponse
		if rr.Code != http.StatusOK || json.Unmarshal(rr.Body.Bytes(), &got) != nil || len(got.Evidence) != 1 || store.passReads != 0 {
			t.Fatalf("passage reads=%d; HTTP %d: %s", store.passReads, rr.Code, rr.Body)
		}
		chunks := decodeAnswerToolResult[chunkread.Result](t, string(got.Evidence[0].Result)).Chunks
		if len(chunks) != 1 || chunks[0].ProductsTotal == nil || *chunks[0].ProductsTotal != 0 {
			t.Fatalf("expected a chunk with no product links: %+v", chunks)
		}
	})
}

func TestAskViewUnresolvedMarkers(t *testing.T) {
	for _, tc := range []struct{ name, reply, want string }{
		{"internal token", "scopo [[chunk]].", "scopo."},
		{"graph prefixes", "resistenza [[8c87aaaa95eb51ab/catalogue_code, 8c87aaaa95eb51ab/speed]] alta", "resistenza alta"},
		{"label after product", "come il [[shop.example:7695|Sample Kit]], il", "come il Sample Kit, il"},
		{"label before product", "il [[Sample Kit|shop.example:7695]] e", "il Sample Kit e"},
		{"uppercase label", "putty [[AB1234XY]] della", "putty AB1234XY della"},
		{"feature key", "tessuti [[-intended_use]]. Viene", "tessuti. Viene"},
		{"broken sequence", "uso [[], [[], [[],.", "uso."},
		{"dangling brackets", "forcella [[],]. I", "forcella. I"},
		{"truncated at end", "testo [[aaaa0000aaaa", "testo"},
		{"truncated before newline", "testo [[aaaa0000aaaa altro\nFatto.", "testo altro\nFatto."},
		{"nested brackets", "precisione [[shop.example:7695-text], [-text-feature]].", "precisione."},
		{"numbers", "The matrix is [[1, 0], [0, 1]].", "The matrix is [[1, 0], [0, 1]]."},
		{"lowercase code", "Use SKU [[ab-1234]] here.", "Use SKU ab-1234 here."},
		{"unclosed prose at end", "The filing says [[consult the clerk first", "The filing says consult the clerk first"},
		{"table cells", "| A | B |\n|---|---|\n| [[Alpha | Beta]] |", "| A | B |\n|---|---|\n| [[Alpha | Beta]] |"},
		{"named ID", "Pick [[product id: shop.example:7695, Sample Kit]].", "Pick Sample Kit."},
		{"question prefix", "Read the manual [[? " + viewDocA + "-c0]].", "Read the manual."},
		{"multiple labels", "See [[? First Label, chunk | Second Label]].", "See First Label, Second Label."},
		{"prefixed passage and name", "Read [[evidence:" + viewDocA + "-c0, Sample Kit]].", "Read Sample Kit."},
		{"prefixed product and name", "Pick [[item:1031, Sample Kit]].", "Pick Sample Kit."},
		{"store without a dot", "Pick [[acme:12345, Sample Kit]].", "Pick Sample Kit."},
		{"web address and name", "See [[https://example.invalid/guide, Sample Kit]].", "See https://example.invalid/guide, Sample Kit."},
		{"time", "Meet at [[Time: 12:30]].", "Meet at Time: 12:30."},
		{"named passage", "Read [[chunk id: manual-1]] first.", "Read first."},
		{"named unknown product", "Pick [[Product ID: missing]] now.", "Pick now."},
		{"name before ID", "Use [[Lamp A: shop.example:9999]].", "Use Lamp A."},
		{"alternative", "Or [[!alt: unknown]] instead.", "Or instead."},
		{"past", "Over [[!past: unknown]] already.", "Over already."},
		{"alternative with name", "Or [[!ALT: Sample Kit]] instead.", "Or Sample Kit instead."},
		{"words as an array", "Flags: [[true, false]].", "Flags: [[true, false]]."},
		{"nested array", "Tensor [[[1, 2]]] here.", "Tensor [[[1, 2]]] here."},
		{"text array", `Rows [["a", "b"], ["c", "d"]].`, `Rows [["a", "b"], ["c", "d"]].`},
		{"escaped bracket", `Write \[[chunk]] as shown.`, `Write \[[chunk]] as shown.`},
		{"table without outer bars", "A | B | C\n---|---|---\nx | [[Alpha | Beta]]", "A | B | C\n---|---|---\nx | [[Alpha | Beta]]"},
		{"label with ID in a table", "| A |\n|---|\n| [[shop.example:7695|Sample Kit]] |", "| A |\n|---|\n| Sample Kit |"},
		{"inline code", "Keep `[[chunk]]`.", "Keep `[[chunk]]`."},
		{"fenced code", "~~~\n[[chunk]]\n~~~", "~~~\n[[chunk]]\n~~~"},
		{"link destination", "[Guide](https://example.invalid/[[chunk]])", "[Guide](https://example.invalid/[[chunk]])"},
		{"link label", "[Guide [[chunk]]](https://example.invalid)", "[Guide [[chunk]]](https://example.invalid)"},
		{"JSON", `{"note":"[[chunk]]"}`, `{"note":"[[chunk]]"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _, _ := newAskViewFixture(t, 3, contentReply(tc.reply))
			s.cfg.Agent.AskView = true
			rr := postAsk(t, s.AskHandler(), `{"question":"Read the manuals"}`)
			var got AskResponse
			if rr.Code != http.StatusOK || json.Unmarshal(rr.Body.Bytes(), &got) != nil || got.Answer != tc.want {
				t.Fatalf("want %q, HTTP %d: %s", tc.want, rr.Code, rr.Body)
			}
		})
	}
}

func TestResponsesUnresolvedMarkers(t *testing.T) {
	const passage = "[[" + viewDocB + "-c0]]"
	for _, tc := range []struct{ name, reply, want string }{
		{"internal token", "Read the manual [[chunk]] for more.", "Read the manual for more."},
		{"label", "Use the [[shop.example:7695|Sample Kit]], then rinse.", "Use the Sample Kit, then rinse."},
		{"beside a resolved marker", "Use [[AB1234XY]] as shown" + passage + " and [[chunk]].", "Use AB1234XY as shown and."},
		// Cleaning never turns a reply into an empty one.
		{"only leftovers", "[[chunk]]", "[[chunk]]"},
		{"only leftovers and punctuation", "[[chunk]].", "[[chunk]]."},
		{"code", "Keep `[[chunk]]`.", "Keep `[[chunk]]`."},
		{"array", "The matrix is [[1, 0], [0, 1]].", "The matrix is [[1, 0], [0, 1]]."},
		{"JSON", `{"note":"[[chunk]]"}`, `{"note":"[[chunk]]"}`},
		// Without a leftover the text keeps its exact spacing.
		{"resolved only", "Two  spaces stay" + passage + "  here.", "Two  spaces stay  here."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _, store := newAskViewFixture(t, 3,
				toolCallReply("find", "search", `{"query":"sample guide","kind":"chunk"}`), contentReply(tc.reply))
			store.chunks = []graph.ChunkSearchRow{{
				ID: viewDocB + "-c0", DocID: viewDocB, Domain: answerTestDomain, Title: "Notes", Text: "Sample passage.",
			}}
			out := checkResponse(t, doReq(t, s.ResponsesHandler(), http.MethodPost, "/v1/agent/responses",
				fmt.Sprintf(`{"domain":%q,"input":"Read the manuals","store":false}`, answerTestDomain), nil))
			var got string
			if json.Unmarshal(out["output_text"], &got) != nil || got != tc.want {
				t.Fatalf("output_text = %s, want %q", out["output_text"], tc.want)
			}
		})
	}
}

func TestAskViewTitleMarkdown(t *testing.T) {
	const marker = "[[" + viewDocB + "-c0]]"
	for _, tc := range []struct{ name, reply, title, display, html string }{
		{"paragraph", marker + ": 350\n\nUse it with water.", "Notes", `\[Notes]`, "[Notes]: 350"},
		{"list", "- " + marker + ": 350\n\nUse it with water.", "Notes", `\[Notes]`, "[Notes]: 350"},
		{"inline link", marker + "(https://example.invalid/x)", "Notes", `\[Notes]`, "[Notes](https://example.invalid/x)"},
		{"reference", "See the notes " + marker + ".\n\n[Notes]: https://example.invalid/manual", "Notes", `\[Notes]`, "See the notes [Notes]."},
		{"adjacent label", "See the notes " + marker + "[Guide].", "Notes", `\[Notes]`, "[Notes][Guide]"},
		{"filename", "See the notes " + marker + ".", "IT_Manual_Flex-CM 2.0.pdf", `[IT_Manual_Flex-CM 2.0.pdf]`, "[IT_Manual_Flex-CM 2.0.pdf]"},
		{"punctuation", "See the notes " + marker + ".", "_Guide_ & tips &copy; &#42; &#x2a; &unknown; `x` < > ~ | \\ [1]", `[\_Guide\_ & tips \&copy; \&#42; \&#x2a; &unknown; \` + "`" + `x\` + "`" + ` \< > \~ \| \\ \[1\]]`,
			"[_Guide_ &amp; tips &amp;copy; &amp;#42; &amp;#x2a; &amp;unknown; `x` &lt; &gt; ~ | \\ [1]]"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _, store := newAskViewFixture(t, 3,
				toolCallReply("find", "search", `{"query":"sample guide","kind":"chunk"}`), contentReply(tc.reply))
			s.cfg.Agent.AskView = true
			store.chunks = []graph.ChunkSearchRow{{
				ID: viewDocB + "-c0", DocID: viewDocB, Domain: answerTestDomain, Title: tc.title, Text: "Sample passage.",
			}}
			rr := postAsk(t, s.AskHandler(), `{"question":"Read the manuals"}`)
			var got AskResponse
			if rr.Code != http.StatusOK || json.Unmarshal(rr.Body.Bytes(), &got) != nil {
				t.Fatalf("HTTP %d: %s", rr.Code, rr.Body)
			}
			if want := strings.Replace(tc.reply, marker, tc.display, 1); got.Answer != want ||
				!strings.Contains(got.AnswerHTML, tc.html) || strings.Contains(got.AnswerHTML, "<a ") {
				t.Errorf("answer %q, HTML %q; want answer %q and literal HTML fragment %q", got.Answer, got.AnswerHTML, want, tc.html)
			}
		})
	}
}
