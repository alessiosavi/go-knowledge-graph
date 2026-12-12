package agent

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/alessiosavi/go-knowledge-graph/internal/config"
	"github.com/alessiosavi/go-knowledge-graph/internal/conversation"
)

func compactionTestConfig(t *testing.T, s *Server, threshold string) {
	t.Helper()
	t.Setenv("GKG_AGENT_COMPACT_TOKENS", threshold)
	cfg, err := config.Load("")
	if err != nil {
		t.Fatal(err)
	}
	cfg.Agent.BaseURL = s.cfg.Agent.BaseURL
	cfg.Agent.Enabled = true
	cfg.Agent.AnswerEnabled = true
	s.cfg.Agent = cfg.Agent
}

const compactionConversationID = "conv_000000000000000000000001"

func seedCompactionReplay(t *testing.T, store conversation.ConversationStore, turns ...conversation.Turn) string {
	t.Helper()
	now := time.Now()
	access := responseAccess(t.Context(), answerTestDomain)
	conv := conversation.Conversation{ID: compactionConversationID, Access: access, CreatedAt: now}
	parent := ""
	for i, turn := range turns {
		rec := conversation.ResponseRecord{
			ID: fmt.Sprintf("fixture-%d", i), ConversationID: conv.ID, PreviousID: parent,
			Access: access, CreatedAt: now, AuthorizationScope: []string{answerTestDomain},
			Turn: turn, Rendered: json.RawMessage("{}"),
		}
		var err error
		if i == 0 {
			err = store.Create(t.Context(), conv, rec)
		} else {
			err = store.Append(t.Context(), rec)
		}
		if err != nil {
			t.Fatal(err)
		}
		parent = rec.ID
	}
	return parent
}

func TestResponsesCompactionFailure(t *testing.T) {
	s, stub := newAnswerHTTPServer(t, answerJourneyStore(), 2, contentReply("invalid summary"))
	compactionTestConfig(t, s, "4000")
	store := conversation.NewMemory(conversation.MemoryOptions{})
	s.SetConversationStore(store)
	parent := seedCompactionReplay(t, store, conversation.Turn{Input: "Older question", Output: strings.Repeat("Long history. ", 2000)})
	reply := postResponse(s, responseBody(`,"previous_response_id":"`+parent+`"`))
	expectAnswerHTTP(t, reply, http.StatusBadGateway, "compaction_failed", "")
	stub.srv.Close()
	if len(stub.requests) != 1 || stub.requests[0]["tools"] != nil {
		t.Fatalf("want one tools-less summarizer request, got %d calls", len(stub.requests))
	}
}

const compactionAlias = "shop.example:lamp-b-variant"

func compactionProvider(t *testing.T, answer string) (*Server, func() []chatRequest) {
	t.Helper()
	var requests []chatRequest
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, err := io.ReadAll(r.Body)
		var req chatRequest
		if err != nil || json.Unmarshal(raw, &req) != nil || len(req.Messages) < 2 {
			t.Error("invalid model request")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		requests = append(requests, req)
		input := (len(raw) + 3) / 4
		if input > 4000 {
			t.Errorf("model input was %d tokens, want at most 4000", input)
		}
		reply := answer
		if strings.Contains(req.Messages[0].Content, "Summarize the conversation incrementally") {
			user := req.Messages[1].Content
			if len(req.Tools) > 0 || req.MaxTokens == nil || *req.MaxTokens > 8000 ||
				strings.Contains(req.Messages[0].Content+user, "Current private instructions") {
				t.Errorf("invalid summarizer request: tools=%d, max_tokens=%v", len(req.Tools), req.MaxTokens)
			}
			var labels []string
			for _, label := range []string{"Left branch", "Right branch", "Next round"} {
				if strings.Contains(user, label) {
					labels = append(labels, label)
				}
			}
			reply = fmt.Sprintf(`{"goals":["Warm lighting [[made-up-mark]]"],"language":"en",
				"preferences":[%q],"product_ids":[%q,"unknown-product"],
				"facts":[{"text":"Weighs 180 g","product_ids":[%q],"chunk_ids":[%q,"unknown-chunk"]},
				{"text":"Unsupported assertion","chunk_ids":["unknown-chunk"]}]}`, strings.Join(labels, ", "), lampB, lampB, responseChunkB)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"choices":[{"message":{"content":%q}}],"usage":{"prompt_tokens":%d,"completion_tokens":100}}`, reply, input)
	}))
	t.Cleanup(provider.Close)
	cfg := enabledCfg(provider.URL)
	cfg.Agent.AnswerEnabled = true
	cfg.Agent.CompactTokens = 4000
	s := NewServer(cfg, nil, nil)
	s.store = &responseAliasStore{answerHTTPStore: answerJourneyStoreWithChunks(responseChunkA, responseChunkB), aliases: map[string]string{compactionAlias: lampB}}
	s.llm.backoff = nil
	return s, func() []chatRequest {
		provider.Close()
		return requests
	}
}

func compactedResponse(t *testing.T, s *Server, parent string) map[string]json.RawMessage {
	t.Helper()
	return checkResponse(t, postResponse(s, `{"input":"Current shopper question: what does the second one weigh?",
		"instructions":"Current private instructions", "domain":"catalog", "previous_response_id":"`+parent+`",
		"include":["passages","usage"]}`))
}

func requireCompactionReplay(t *testing.T, store conversation.ConversationStore, id string, turns int) conversation.Replay {
	t.Helper()
	replay, err := store.Replay(t.Context(), responseAccess(t.Context(), answerTestDomain), id)
	if err != nil {
		t.Fatal(err)
	}
	if len(replay.Turns) != turns {
		t.Fatalf("replay has %d turns, want %d", len(replay.Turns), turns)
	}
	return replay
}

func TestResponsesCompactionJourneys(t *testing.T) {
	for _, backend := range []string{"memory", "sqlite"} {
		t.Run(backend, func(t *testing.T) {
			logs := captureAskLogs(t)
			var store conversation.ConversationStore = conversation.NewMemory(conversation.MemoryOptions{})
			path := filepath.Join(t.TempDir(), "state.db")
			open := func() *conversation.SQLite {
				db, err := conversation.OpenSQLite(t.Context(), conversation.SQLiteOptions{Path: path})
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = db.Close() })
				return db
			}
			if backend == "sqlite" {
				store = open()
			}
			parent := seedCompactionReplay(t, store, conversation.Turn{Input: "Oldest question", Output: strings.Repeat("Long history. ", 2100)},
				conversation.Turn{
					Input: "Latest question", Output: "Two lamps are suitable.", Cards: []string{lampA, lampB},
					ContextProductIDs: []string{compactionAlias},
					Evidence: conversation.Evidence{
						Products:      []conversation.ProductRef{{ID: lampA}, {ID: lampB, Aliases: []string{compactionAlias}}},
						Passages:      []conversation.PassageRef{{ID: responseChunkB, DocumentID: "doc-b"}},
						CitedPassages: []string{responseChunkB},
					},
				})
			const answer = "The second one [[" + lampB + "]] weighs 180 g [[" + responseChunkB + "]]."
			s, captured := compactionProvider(t, answer)
			s.cfg.Agent.Log = config.AgentLogCalls
			s.SetConversationStore(conversation.NewCache(store, 64, 1<<20))
			out := compactedResponse(t, s, parent)
			id := responseID(t, out)
			if !strings.Contains(string(out["products"]), lampB) || !strings.Contains(string(out["products"]), compactionAlias) ||
				!strings.Contains(string(out["passages"]), responseChunkB) || out["stored"] != nil {
				t.Fatalf("compacted continuation lost scoped evidence: %v", out)
			}
			requests := captured()
			if len(requests) < 3 {
				t.Fatalf("want multiple summary windows and an answer, got %d calls", len(requests))
			}
			if user := requests[0].Messages[1].Content; !strings.Contains(user, "Oldest question") || strings.Contains(user, "Latest question") {
				t.Fatal("summarizer did not process the replay oldest first")
			}
			final := requests[len(requests)-1].Messages[1].Content
			if !strings.Contains(final, "Checkpoint summary:") || strings.Contains(final, "Long history") ||
				!strings.Contains(final, fmt.Sprintf("[%q, %q]", lampA, lampB)) || strings.Contains(final, "unknown-") {
				t.Fatalf("unexpected answer prompt after compaction: %s", final)
			}
			var usage responseUsage
			if err := json.Unmarshal(out["usage"], &usage); err != nil || usage.OutputTokens != 100*int64(len(requests)) || usage.Estimated || usage.Steps != 0 {
				t.Fatalf("compaction usage = %+v (%v)", usage, err)
			}
			entries := logRecords(t, logs.String(), "agent compaction window")
			if len(entries) != len(requests)-1 {
				t.Fatalf("compaction events (calls mode): got %d, want %d", len(entries), len(requests)-1)
			}
			for i, entry := range entries {
				wantLogFields(t, entry, map[string]any{"ask_id": id, "route": "responses", "window": float64(i + 1), "summary": nil})
			}

			if requireCompactionReplay(t, store, parent, 2).Checkpoint != nil {
				t.Fatal("compaction modified the parent")
			}
			compacted := requireCompactionReplay(t, store, id, 1)
			cp := compacted.Checkpoint
			if cp == nil || !slices.Equal(cp.Cards, []string{lampA, lampB}) || !strings.Contains(cp.Summary, "Weighs 180 g") ||
				strings.Contains(cp.Summary, "unknown-") || !strings.Contains(cp.Summary, "Warm lighting [[made-up-mark]]") ||
				strings.Contains(cp.Summary, "Unsupported assertion") {
				t.Fatalf("invalid checkpoint: %+v", cp)
			}
			if db, ok := store.(*conversation.SQLite); ok {
				if err := db.Close(); err != nil {
					t.Fatal(err)
				}
				store = open()
				restarted := requireCompactionReplay(t, store, id, 1)
				if restarted.Checkpoint == nil || restarted.Checkpoint.Summary != cp.Summary || !slices.Equal(restarted.Checkpoint.Cards, cp.Cards) {
					t.Fatalf("restart lost checkpoint: %+v", restarted.Checkpoint)
				}
				after, capturedAfter := compactionProvider(t, answer)
				after.SetConversationStore(conversation.NewCache(store, 64, 1<<20))
				again := compactedResponse(t, after, id)
				if !strings.Contains(string(again["products"]), lampB) || !strings.Contains(string(again["passages"]), responseChunkB) || len(capturedAfter()) != 1 {
					t.Fatal("restart did not continue from the checkpoint and tail")
				}
			}
		})
	}
}

func TestResponsesCompactionForksAndRepeat(t *testing.T) {
	for _, backend := range []string{"memory", "sqlite"} {
		t.Run(backend, func(t *testing.T) {
			var store conversation.ConversationStore = conversation.NewMemory(conversation.MemoryOptions{})
			if backend == "sqlite" {
				db, err := conversation.OpenSQLite(t.Context(), conversation.SQLiteOptions{Path: filepath.Join(t.TempDir(), "state.db")})
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = db.Close() })
				store = db
			}
			s, stop := compactionProvider(t, "Continued.")
			s.SetConversationStore(conversation.NewCache(store, 64, 1<<20))
			root := seedCompactionReplay(t, store, conversation.Turn{Input: "Common root"})
			appendLong := func(id, parent, label string) {
				t.Helper()
				if err := store.Append(t.Context(), conversation.ResponseRecord{
					ID: id, ConversationID: compactionConversationID, PreviousID: parent, Access: responseAccess(t.Context(), answerTestDomain),
					CreatedAt: time.Now(), AuthorizationScope: []string{answerTestDomain}, Rendered: json.RawMessage("{}"),
					Turn: conversation.Turn{Input: label, Output: strings.Repeat("日本語 ", 2100)},
				}); err != nil {
					t.Fatal(err)
				}
			}
			appendLong("left", root, "Left branch")
			appendLong("right", root, "Right branch")
			left := responseID(t, compactedResponse(t, s, "left"))
			right := responseID(t, compactedResponse(t, s, "right"))
			appendLong("next", left, "Next round")
			next := responseID(t, compactedResponse(t, s, "next"))
			stop()

			for _, tc := range []struct{ id, want, other string }{
				{left, "Left branch", "Right branch"}, {right, "Right branch", "Left branch"}, {next, "Left branch, Next round", "Right branch"},
			} {
				replay := requireCompactionReplay(t, store, tc.id, 1)
				if cp := replay.Checkpoint; cp == nil || !strings.Contains(cp.Summary, tc.want) || strings.Contains(cp.Summary, tc.other) {
					t.Fatalf("wrong checkpoint on %s: %+v", tc.id, cp)
				}
			}
			if requireCompactionReplay(t, store, root, 1).Checkpoint != nil || requireCompactionReplay(t, store, "right", 2).Checkpoint != nil {
				t.Fatal("compaction changed an ancestor or sibling")
			}
		})
	}
}

func TestResponsesCompactionRechecksFullRequest(t *testing.T) {
	s, captured := compactionProvider(t, "Should not answer.")
	for range 2 {
		s.llm.observePromptTokens(measuredPromptSample(t, 12000, 3000))
	}
	store := conversation.NewMemory(conversation.MemoryOptions{})
	s.SetConversationStore(store)
	root := seedCompactionReplay(t, store, conversation.Turn{Input: "Question", Output: strings.Repeat("Long history. ", 2100)})
	// A non-empty instruction enables the caller layer in the measured request.
	in := responsePromptInput{input: "Find lamps", instructions: " ", maxProducts: s.cfg.Agent.AnswerProductLimit(), callLimit: s.cfg.Agent.ToolCallLimit()}
	prompt := buildResponsePrompts(ensureAnswerScope(t.Context(), answerTestDomain), s.cfg, in)
	prompt.messages[0].Content = prompt.finalSystem
	wire, err := marshalChatRequest(s.chatRequest(nil, prompt.messages))
	if err != nil {
		t.Fatal(err)
	}
	// The tools-less base fits, but the checkpoint adds enough wire bytes
	// to put the compacted request over the limit.
	instructions := strings.Repeat(" ", int(s.responseInputBytes())-len(wire)+len(in.instructions)-20)
	out := postResponse(s, responseBody(`,"previous_response_id":"`+root+`","instructions":"`+instructions+`"`))
	expectAnswerHTTP(t, out, http.StatusBadGateway, "compaction_failed", "")
	requests := captured()
	if len(requests) < 2 || len(requests[len(requests)-1].Tools) != 0 {
		t.Fatal("an oversized answer was sent after compaction")
	}
	if requireCompactionReplay(t, store, root, 1).Checkpoint != nil {
		t.Fatal("a failed compaction modified the parent")
	}
	assertNoCompactionDescendant(t, store, out)
}

func TestResponsesPreflightStopsRequestedTools(t *testing.T) {
	toolReply := toolCallReply("search", "search", lampSearch)
	var wire chatWireResponse
	if err := json.Unmarshal([]byte(toolReply.body), &wire); err != nil {
		t.Fatal(err)
	}
	wire.Choices[0].Message.ReasoningContent = strings.Repeat("Reasoning with a long context. ", 1000)
	body, err := json.Marshal(wire)
	if err != nil {
		t.Fatal(err)
	}
	toolReply.body = string(body)
	graph := answerJourneyStore()
	s, stub := newAnswerHTTPServer(t, graph, 3, toolReply, contentReply("Finished without more tools."))
	s.cfg.Agent.CompactTokens = 6500
	out := checkResponse(t, postResponse(s, responseBody(`,"include":["tool_calls"]`)))
	stub.srv.Close()
	if len(stub.requests) != 2 || stub.requests[0]["tools"] == nil || stub.requests[1]["tools"] != nil ||
		len(requestMessages(t, stub.requests[1])) != 2 || string(out["tool_calls"]) != "[]" ||
		string(out["output_text"]) != `"Finished without more tools."` {
		t.Fatalf("expected a tools-less final turn without executing the oversized tool round: %v", out)
	}
}

func TestResponsesPreflightRejectsOversizedFinal(t *testing.T) {
	s, stub := newAnswerHTTPServer(t, answerJourneyStore(), 2)
	s.cfg.Agent.ContextWindowTokens = 9000 // Less than the 8,000 output reserve plus headroom.
	out := checkResponse(t, postResponse(s, responseBody("")))
	stub.srv.Close()
	if len(stub.requests) != 0 || string(out["status"]) != `"failed"` {
		t.Fatalf("expected a failed response without a model call: %v", out)
	}
}

func TestResponsesPreflightCalibratesMeasuredUsage(t *testing.T) {
	first := &client{model: "one"}
	second := &client{model: "two"}
	high := measuredPromptSample(t, 9000, 1)
	low := measuredPromptSample(t, 9000, 9000)
	first.observePromptTokens(high)
	if got := first.promptTokenRatio(); got != 3 {
		t.Fatalf("one sample moved the ratio to %g, want 3", got)
	}
	first.observePromptTokens(low)
	if got := first.promptTokenRatio(); got != 3.75 {
		t.Fatalf("median of clamped samples = %g, want 3.75", got)
	}
	four := measuredPromptSample(t, 12000, 3000)
	for range 16 {
		first.observePromptTokens(four)
	}
	first.observePromptTokens(measuredPromptSample(t, (8<<10)-1, 1))
	first.observePromptTokens(chatReply{requestBytes: 12000}) // Missing usage.
	if got := first.promptTokenRatio(); got != 4 {
		t.Errorf("calibrated ratio = %g, want 4", got)
	}
	for range 8 {
		first.observePromptTokens(low)
	}
	if got := first.promptTokenRatio(); got != 3.5 {
		t.Errorf("rolling median = %g, want 3.5", got)
	}
	if got := second.promptTokenRatio(); got != 3 {
		t.Errorf("other model's ratio = %g, want 3", got)
	}
}

func measuredPromptSample(t *testing.T, requestBytes, input int) chatReply {
	t.Helper()
	reply := chatReply{requestBytes: requestBytes}
	if err := json.Unmarshal(fmt.Appendf(nil, `{"prompt_tokens":%d,"completion_tokens":120}`, input), &reply.usage); err != nil {
		t.Fatal(err)
	}
	return reply
}

func TestResponsesPreflightReservesOutputAndHeadroom(t *testing.T) {
	s, stub := newAnswerHTTPServer(t, answerJourneyStore(), 2, contentReply("Finished within the budget."))
	const inputLimit = 3000
	outputLimit := 777
	s.cfg.Agent.ContextWindowTokens = inputLimit + outputLimit + responseContextHeadroom
	s.cfg.Agent.MaxTokens = &outputLimit
	out := checkResponse(t, postResponse(s, responseBody("")))
	stub.srv.Close()
	if len(stub.requests) != 1 || stub.requests[0]["tools"] != nil || float64(len(stub.requestBodies[0])) > inputLimit*minBytesPerPromptToken ||
		string(out["output_text"]) != `"Finished within the budget."` {
		t.Fatalf("expected a tools-less final turn within the configured budget: %v", out)
	}
}
