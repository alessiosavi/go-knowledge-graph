package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/alessiosavi/go-knowledge-graph/internal/conversation"
	"github.com/alessiosavi/go-knowledge-graph/internal/vocabulary"
)

const termGeminiExtraContent = `{"google":{"thought_signature":"skip_thought_signature_validator"}}`

func termTestTransport(handler http.HandlerFunc) http.RoundTripper {
	return roundTripFunc(func(r *http.Request) (*http.Response, error) {
		defer r.Body.Close()
		w := httptest.NewRecorder()
		handler(w, r)
		return w.Result(), nil
	})
}

func TestTermSyntheticToolSignatures(t *testing.T) {
	const modelExtra = `{ "google": {"thought_signature":"model\u002b<&"}, "future": [1, 2] }`
	for _, tc := range []struct {
		name, baseURL, input, rule, syntheticExtra string
		syntheticCalls                             int
	}{
		{"ask", "https://generativelanguage.googleapis.com/v1beta/openai", termJourneyPhrase, "can mean", termGeminiExtraContent, 1},
		{"resolved", "https://aiplatform.googleapis.com/v1", termJourneyPhrase + " drive", "Use this meaning.", termGeminiExtraContent, 4},
		{"no_product", "https://US-central1-aiplatform.googleapis.com:443/v1", termJourneyPhrase + " gauge", "No catalogue product was verified", termGeminiExtraContent, 1},
		{"openai_compatible", "https://proxy.us-central1-aiplatform.googleapis.com/v1", termJourneyPhrase, "can mean", "", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			model := toolCallReply("model-search", "search", lampSearch)
			model.body = strings.Replace(model.body, `"id":"model-search"`, `"id":"model-search","extra_content":`+modelExtra, 1)
			s, _, startup := newTermStepServerForEndpoint(t, tc.baseURL)
			s.SetVocabulary(startup)
			replies := []stubResponse{model, contentReply("I have a reply.")}
			var requests []chatRequest
			s.llm.http.Transport = termTestTransport(func(w http.ResponseWriter, r *http.Request) {
				var req chatRequest
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
					t.Fatal(err)
				}
				if len(requests) >= len(replies) {
					t.Fatal("unexpected provider request")
				}
				reply := replies[len(requests)]
				requests = append(requests, req)
				w.WriteHeader(reply.status)
				io.WriteString(w, reply.body)
			})
			checkResponse(t, termPost(s, t.Context(), map[string]any{"input": tc.input, "store": false, "max_tool_calls": 1}))
			if len(requests) != 2 {
				t.Fatalf("provider requests = %d, want initial and forced final", len(requests))
			}
			for i, phase := range []string{"initial", "final"} {
				req := requests[i]
				if (len(req.Tools) == 0) != (phase == "final") || !strings.Contains(req.Messages[0].Content, tc.rule) {
					t.Fatalf("%s request has the wrong term rule or tool availability", phase)
				}
				syntheticCalls, modelCalls := 0, 0
				for _, msg := range req.Messages {
					for _, call := range msg.ToolCalls {
						if strings.HasPrefix(call.ID, "gkg_term_") {
							syntheticCalls++
							if got := string(call.ExtraContent); got != tc.syntheticExtra {
								t.Errorf("%s %s extra_content = %q, want %q", phase, call.ID, got, tc.syntheticExtra)
							}
						}
						if call.ID == "model-search" {
							modelCalls++
							if got := string(call.ExtraContent); got != modelExtra {
								t.Errorf("%s model extra_content = %q, want %q", phase, got, modelExtra)
							}
						}
					}
				}
				if syntheticCalls != tc.syntheticCalls || modelCalls != i {
					t.Errorf("%s calls: got %d synthetic and %d model, want %d synthetic and %d model", phase, syntheticCalls, modelCalls, tc.syntheticCalls, i)
				}
			}
		})
	}
}

func TestTermClosedSchemaProvider(t *testing.T) {
	for _, tc := range []struct {
		name, input string
		wantCallIDs []string
	}{
		{"ordinary", "Show lamps", nil},
		{"term", termJourneyPhrase, []string{"gkg_term_1"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _, startup := newTermStepServerForEndpoint(t, "https://provider.invalid/v1")
			s.SetVocabulary(startup)
			var callIDs []string
			s.llm.http.Transport = termTestTransport(func(w http.ResponseWriter, r *http.Request) {
				var req struct {
					Messages []struct {
						ToolCalls []json.RawMessage `json:"tool_calls"`
					} `json:"messages"`
				}
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
					t.Fatal(err)
				}
				for _, msg := range req.Messages {
					for _, raw := range msg.ToolCalls {
						var call struct {
							ID       string          `json:"id"`
							Type     string          `json:"type"`
							Function json.RawMessage `json:"function"`
						}
						decoder := json.NewDecoder(bytes.NewReader(raw))
						decoder.DisallowUnknownFields()
						if err := decoder.Decode(&call); err != nil {
							http.Error(w, err.Error(), http.StatusBadRequest)
							return
						}
						callIDs = append(callIDs, call.ID)
					}
				}
				io.WriteString(w, contentReply("A reply.").body)
			})
			out := checkResponse(t, termPost(s, t.Context(), map[string]any{"input": tc.input, "store": false}))
			if string(out["status"]) != `"completed"` || !slices.Equal(callIDs, tc.wantCallIDs) {
				t.Fatalf("status = %s, call IDs = %v, want completed with %v", out["status"], callIDs, tc.wantCallIDs)
			}
		})
	}
}

func TestTermG5WithSignatureValidatingProvider(t *testing.T) {
	for _, tc := range []struct{ name, baseURL, wantExtra string }{
		{"gemini", "https://generativelanguage.googleapis.com/v1beta/openai", termGeminiExtraContent},
		{"openai_compatible", "https://generativelanguage.googleapis.com.example/v1", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, sim, startup := newTermStepServerForEndpoint(t, tc.baseURL)
			s.SetVocabulary(startup)
			s.llm.backoff = []time.Duration{0}
			wantIDs := []string{"gkg_term_1", "gkg_term_2", "gkg_term_3", "gkg_term_4"}
			attempts := 0
			s.llm.http.Transport = termTestTransport(func(w http.ResponseWriter, r *http.Request) {
				var req chatRequest
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
					t.Fatal(err)
				}
				attempts++
				var gotIDs []string
				validExtra := true
				for _, msg := range req.Messages {
					if msg.Role != "assistant" {
						continue
					}
					for _, call := range msg.ToolCalls {
						gotIDs = append(gotIDs, call.ID)
						if got := string(call.ExtraContent); got != tc.wantExtra {
							t.Errorf("attempt %d %s extra_content = %q, want %q", attempts, call.ID, got, tc.wantExtra)
							validExtra = false
						}
					}
				}
				if !slices.Equal(gotIDs, wantIDs) {
					t.Errorf("attempt %d tool call IDs = %v, want %v", attempts, gotIDs, wantIDs)
				}
				if !validExtra {
					http.Error(w, "unexpected tool call metadata", http.StatusBadRequest)
					return
				}
				if attempts == 1 {
					http.Error(w, "temporary provider failure", http.StatusServiceUnavailable)
					return
				}
				io.WriteString(w, contentReply(termJourneyMarkDrive).body)
			})
			out := checkResponse(t, termPost(s, t.Context(), map[string]any{"input": "I mean the drive", "store": false,
				"context": AnswerContext{History: []HistoryTurn{
					{Role: "user", Text: "Show the " + termJourneyPhrase}, {Role: "assistant", Text: termJourneyAskBack},
				}}}))
			if attempts != 2 || string(out["status"]) != `"completed"` || sim.query != "I mean the drive geared drive" {
				t.Fatalf("expected completed RESOLVED turn after two attempts, got status %s with query %q after %d attempts", out["status"], sim.query, attempts)
			}
			assertTermCards(t, out, []string{lampA, lampB, "shop.example:e"})
		})
	}
}

func TestTermStoredAskContinuation(t *testing.T) {
	for _, tc := range []struct {
		name, input string
		store       bool
		context     AnswerContext
	}{
		{name: "unstored_reply", input: "I mean the drive"},
		{name: "saved_history_delta", input: "Which " + termJourneyPhrase + " products do you have?", store: true,
			context: AnswerContext{History: []HistoryTurn{{Role: "user", Text: "I mean the drive"}, {Role: "assistant", Text: "Understood."}}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, stub, _, startup := newTermStepServer(t, contentReply(termJourneyAskBack), contentReply(termJourneyMarkDrive))
			s.SetVocabulary(startup)
			memory := conversation.NewMemory(conversation.MemoryOptions{})
			s.SetConversationStore(memory)
			first := checkResponse(t, termPost(s, t.Context(), map[string]any{"input": termJourneyPhrase}))
			parent := responseID(t, first)
			replay, err := memory.Replay(t.Context(), responseAccess(t.Context(), answerTestDomain), parent)
			if err != nil || len(replay.Turns) != 1 || len(replay.Turns[0].Evidence.CitedPassages) != 2 {
				t.Fatalf("initial ASK was not stored with its passages: %s (%v)", first["passages"], err)
			}
			out := checkResponse(t, termPost(s, t.Context(), map[string]any{
				"input": tc.input, "previous_response_id": parent, "store": tc.store, "context": tc.context,
			}))
			stub.srv.Close()
			if len(stub.requests) != 2 || !strings.Contains(requestMessages(t, stub.requests[1])[0]["content"].(string), "Use this meaning.") {
				t.Fatal("continuation did not send the RESOLVED prompt")
			}
			assertTermCards(t, out, []string{lampA, lampB, "shop.example:e"})
		})
	}
}

func TestTermAskProjectsVerifiedDocumentMetadata(t *testing.T) {
	s, _, sim, startup := newTermStepServer(t, contentReply(termJourneyAskBack))
	s.SetVocabulary(startup)
	date, source := time.Date(2024, time.January, 2, 0, 0, 0, 0, time.UTC), "caller"
	for id, doc := range sim.docs {
		doc.DocumentDate, doc.DocumentDateSource = &date, &source
		sim.docs[id] = doc
	}
	sim.readDocs = func(ctx context.Context) error { <-ctx.Done(); return ctx.Err() }
	deadline, reserve := 100*time.Millisecond, time.Second
	s.cfg.Term.Deadline, s.cfg.Term.ReplyReserve = &deadline, &reserve
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	out := checkResponse(t, termPost(s, ctx, map[string]any{"input": termJourneyPhrase, "store": false}))
	if sim.passReads != 2 || sim.documentReads != 0 {
		t.Fatalf("passage reads=%d; document reads=%d", sim.passReads, sim.documentReads)
	}
	passages := termResponsePassages(t, out)
	if len(passages) != 2 {
		t.Fatalf("ASK projected %d passages, want 2", len(passages))
	}
	for _, p := range passages {
		doc := sim.docs[p.ChunkID]
		if p.DocumentID == "" || p.DocumentID != doc.DocumentID || p.DocumentTitle != doc.Title || p.Source != doc.Source ||
			p.DocumentDate == nil || !p.DocumentDate.Equal(date) || p.DocumentDateSource == nil || *p.DocumentDateSource != source {
			t.Errorf("projection lost verified document metadata: %+v", p)
		}
	}
	assertTermCards(t, out, nil)
}

func TestTermAskProjectionReadUsesTermBudget(t *testing.T) {
	s, stub, sim, startup := newTermStepServer(t, contentReply("Please try again."))
	s.SetVocabulary(startup)
	sim.readCards = func(ctx context.Context) error { <-ctx.Done(); return ctx.Err() }
	deadline, reserve := 100*time.Millisecond, time.Second
	s.cfg.Term.Deadline, s.cfg.Term.ReplyReserve = &deadline, &reserve
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	out := checkResponse(t, termPost(s, ctx, map[string]any{"input": termJourneyPhrase, "store": false}))
	assertTermFailurePrompt(t, stub)
	if sim.passReads != 2 || sim.cardReads != 1 || sim.documentReads != 0 || len(termResponsePassages(t, out)) != 0 {
		t.Fatalf("passage reads=%d card reads=%d document reads=%d reply passages=%s", sim.passReads, sim.cardReads, sim.documentReads, out["passages"])
	}
	assertTermCards(t, out, nil)
}

func TestTermZeroBudgetPreflightsOnlyFinalPrompt(t *testing.T) {
	s, stub, sim, startup := newTermStepServer(t, contentReply("Please try again."))
	s.SetVocabulary(startup)
	s.timeout = 3500 * time.Millisecond
	ctx := ensureAnswerScope(t.Context(), answerTestDomain)
	base := s.chatRequest(nil, nil)
	base.Tools, base.ToolChoice = modelTools[true], "auto"
	answer := &answerLoopState{
		answerRun: answerRun{maxProducts: s.cfg.Agent.AnswerProductLimit()},
		responses: &responseRunState{},
	}
	req, prompt, err := s.buildResponsesRequest(ctx, termJourneyPhrase, answer, s.cfg.Agent.ToolCallLimit(), base)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := marshalChatRequest(req)
	if err != nil {
		t.Fatal(err)
	}
	s.cfg.Agent.CompactTokens = (len(raw) + 2) / 3
	prompt.appendTermRule(termRule(vocabulary.Decision{Phrase: termJourneyPhrase}, TermRetrievalFailed))
	req.Messages = prompt.messages
	if err := s.responsePreflight(req); !errors.Is(err, errResponseTokenBudget) {
		t.Fatalf("unused tool request should exceed input budget: %v", err)
	}
	if err := s.responsePreflight(prompt.finalRequest(req)); err != nil {
		t.Fatalf("tools-less failure request must fit: %v", err)
	}
	out := checkResponse(t, termPost(s, t.Context(), map[string]any{"input": termJourneyPhrase, "store": false}))
	assertTermFailurePrompt(t, stub)
	if sim.query != "" || sim.passReads != 0 || sim.cardReads != 0 || sim.documentReads != 0 {
		t.Fatalf("zero-budget fallback performed graph retrieval: query=%q passages=%d cards=%d documents=%d", sim.query, sim.passReads, sim.cardReads, sim.documentReads)
	}
	assertTermCards(t, out, nil)
}

func TestTermFailureUsesToolsLessProviderFallback(t *testing.T) {
	for _, name := range []string{"ordinary", "term"} {
		t.Run(name, func(t *testing.T) {
			s, stub, _, startup := newTermStepServer(t, stubResponse{status: http.StatusBadGateway, body: `{"error":{"message":"temporary failure"}}`})
			if name == "term" {
				s.SetVocabulary(startup)
			}
			s.cfg.Agent.CompactTokens = 4300
			s.timeout = 3500 * time.Millisecond
			out := checkResponse(t, termPost(s, t.Context(), map[string]any{"input": termJourneyPhrase, "store": false}))
			if name == "term" {
				assertTermFailurePrompt(t, stub)
			} else {
				stub.srv.Close()
				if len(stub.requests) != 1 || stub.requests[0]["tools"] != nil {
					t.Fatalf("expected one tools-less request; requests=%d", len(stub.requests))
				}
			}
			if string(out["status"]) != `"failed"` || !strings.Contains(string(out["warnings"]), `"final_turn_failed"`) {
				t.Fatalf("expected structured final turn failure, got %s %s", out["status"], out["warnings"])
			}
		})
	}
}

func TestTermParentCancellationPropagates(t *testing.T) {
	s, stub, sim, startup := newTermStepServer(t)
	s.SetVocabulary(startup)
	parent, cancel := context.WithCancel(t.Context())
	defer cancel()
	sim.readPassage = func(ctx context.Context) error {
		cancel()
		return ctx.Err()
	}
	_, err := s.runStructuredAnswer(parent, answerRequest{Domain: answerTestDomain, Question: termJourneyPhrase}, []string{startup.active[answerTestDomain].Scope.Store}, &responseRunState{}, nil)
	stub.srv.Close()
	if !errors.Is(err, context.Canceled) || len(stub.requests) != 0 || sim.passReads != 1 {
		t.Fatalf("cancellation error=%v; provider requests=%d; passage reads=%d", err, len(stub.requests), sim.passReads)
	}
}

func assertTermFailurePrompt(t *testing.T, stub *llmStub) {
	t.Helper()
	stub.srv.Close()
	if len(stub.requests) != 1 || stub.requests[0]["tools"] != nil || stub.requests[0]["tool_choice"] != nil {
		t.Fatalf("expected one tools-less request, got %d requests", len(stub.requests))
	}
	messages := requestMessages(t, stub.requests[0])
	if len(messages) != 2 || !strings.Contains(messages[0]["content"].(string), "the catalogue and the store documents could not be checked now") {
		t.Fatal("provider did not receive the retrieval failure rule without evidence")
	}
}

func TestSyntheticToolExtraForEndpointAcceptsRootDot(t *testing.T) {
	for _, base := range []string{
		"https://generativelanguage.googleapis.com./v1beta/openai",
		"https://aiplatform.googleapis.com./v1",
		"https://us-central1-aiplatform.googleapis.com.:443/v1",
	} {
		if got := syntheticToolExtraForEndpoint(base); got != termGeminiExtraContent {
			t.Errorf("syntheticToolExtraForEndpoint(%q) = %q, want the Gemini placeholder", base, got)
		}
	}
}
