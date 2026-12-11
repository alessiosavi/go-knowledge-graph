package agent

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/alessiosavi/go-knowledge-graph/internal/conversation"
)

type compactionTransport func(*http.Request) (*http.Response, error)

func (f compactionTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func compactionReviewServer(t *testing.T, model func(chatRequest, int) string) (*Server, *int) {
	t.Helper()
	cfg := enabledCfg("http://mock.invalid")
	cfg.Agent.AnswerEnabled = true
	cfg.Agent.CompactTokens = 4000
	s := NewServer(cfg, nil, nil)
	s.store = answerJourneyStore()
	s.llm.backoff = nil
	count := 0
	s.llm.http = &http.Client{Transport: compactionTransport(func(req *http.Request) (*http.Response, error) {
		count++
		defer req.Body.Close()
		var body chatRequest
		if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
			t.Fatal(err)
		}
		reply := model(body, count)
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(contentReply(reply).body)), Header: make(http.Header)}, nil
	})}
	return s, &count
}

func TestReviewReplayBudgetCliff(t *testing.T) {
	s, count := compactionReviewServer(t, func(req chatRequest, call int) string {
		if strings.Contains(req.Messages[0].Content, "Summarize the conversation") {
			return `{"goals":["remember old details"]}`
		}
		return "I remember."
	})
	// Fix the ratio at four so this probe isolates the replay budget
	// decision from the conservative cold-start estimate.
	for range 2 {
		s.llm.observePromptTokens(measuredPromptSample(t, 12000, 3000))
	}
	store := conversation.NewMemory(conversation.MemoryOptions{})
	s.SetConversationStore(store)
	if control := checkResponse(t, postResponse(s, responseBody(""))); string(control["status"]) != `"completed"` {
		t.Fatalf("no-replay control did not fit: %s", control["status"])
	}
	text := strings.Repeat("Previously discussed. ", 700)
	ref := responsePromptReference{replayedTurns: []HistoryTurn{{Role: "user", Text: "Previous question"}, {Role: "assistant", Text: text}}}
	if fits, err := s.replayFits(ref, 4000); !fits || err != nil {
		t.Fatalf("want replay alone to fit: %v %v", fits, err)
	}
	parent := seedCompactionReplay(t, store, conversation.Turn{Input: "Previous question", Output: text})
	before := *count
	out := checkResponse(t, postResponse(s, responseBody(`,"previous_response_id":"`+parent+`"`)))
	if string(out["status"]) != `"completed"` {
		replay, err := store.Replay(t.Context(), responseAccess(t.Context(), answerTestDomain), responseID(t, out))
		t.Fatalf("replay alone fits, empty-replay control succeeds, continuation status=%s, provider calls=%d, stored descendant=%t, checkpoint=%t", out["status"], *count-before, err == nil, replay.Checkpoint != nil)
	}
}

func TestReviewEmptySummary(t *testing.T) {
	s, count := compactionReviewServer(t, func(req chatRequest, call int) string {
		if strings.Contains(req.Messages[0].Content, "Summarize the conversation") {
			return "{}"
		}
		return "Continued without the old constraint."
	})
	store := conversation.NewMemory(conversation.MemoryOptions{})
	s.SetConversationStore(store)
	parent := seedCompactionReplay(t, store, conversation.Turn{Input: "Never exceed EUR 50", Output: strings.Repeat("Specific old constraints. ", 850)})
	res := postResponse(s, responseBody(`,"previous_response_id":"`+parent+`"`))
	if res.Code == http.StatusOK {
		out := checkResponse(t, res)
		replay := requireCompactionReplay(t, store, responseID(t, out), 1)
		if replay.Checkpoint == nil {
			t.Fatal("expected to observe bad checkpoint")
		}
		t.Fatalf("invalid empty summary stored: checkpoint=%q, status=%s, provider calls=%d", replay.Checkpoint.Summary, out["status"], *count)
	}
	expectAnswerHTTP(t, res, http.StatusBadGateway, "compaction_failed", "")
}

func TestReviewCalibrationOutlier(t *testing.T) {
	s, _ := compactionReviewServer(t, nil)
	reply := measuredPromptSample(t, 2000, 1)
	req := s.chatRequest(nil, []chatMessage{{Role: "user", Content: strings.Repeat("a", 22000)}})
	if err := s.responsePreflight(req); err != errResponseTokenBudget {
		t.Fatalf("control: want preflight rejection, got %v", err)
	}
	s.llm.observePromptTokens(reply)
	if err := s.responsePreflight(req); err != errResponseTokenBudget {
		t.Fatalf("one small anomalous sample changed the ratio to %.1f bytes/token and admitted request: %v", s.llm.promptTokenRatio(), err)
	}
}

func TestReviewCompactedFinalStillFits(t *testing.T) {
	s, count := compactionReviewServer(t, func(req chatRequest, call int) string {
		if strings.Contains(req.Messages[0].Content, "Summarize the conversation") {
			return `{"constraints":["max EUR 50"]}`
		}
		if len(req.Tools) != 0 || !strings.Contains(req.Messages[1].Content, "max EUR 50") {
			t.Fatalf("want tools-less final with budget in replay: %+v", req.Messages)
		}
		return "I remember."
	})
	store := conversation.NewMemory(conversation.MemoryOptions{})
	s.SetConversationStore(store)
	parent := seedCompactionReplay(t, store, conversation.Turn{Input: "Previous question", Output: strings.Repeat("Previously discussed. ", 1000)})
	instructions := strings.Repeat("words ", 1000)
	fields := `,"instructions":"` + instructions + `"`
	ref := responsePromptReference{checkpointSummary: `{"constraints":["max EUR 50"]}`}
	prompt := buildResponsePrompts(ensureAnswerScope(t.Context(), answerTestDomain), s.cfg, responsePromptInput{
		input: "Find lamps", instructions: instructions, maxProducts: s.cfg.Agent.AnswerProductLimit(), callLimit: s.cfg.Agent.ToolCallLimit(), reference: ref,
	}, strings.Repeat("0", 16))
	prompt.messages[0].Content = prompt.finalSystem
	if err := s.responsePreflight(s.chatRequest(nil, prompt.messages)); err != nil {
		t.Fatalf("test qualification: compacted budget-final does not fit: %v", err)
	}
	res := postResponse(s, responseBody(fields+`,"previous_response_id":"`+parent+`"`))
	if res.Code != http.StatusOK {
		t.Fatalf("compacted budget-final fits, provider calls=%d, status=%d body=%s", *count, res.Code, res.Body)
	}
	out := checkResponse(t, res)
	replay := requireCompactionReplay(t, store, responseID(t, out), 1)
	if string(out["status"]) != `"completed"` || replay.Checkpoint == nil ||
		!strings.Contains(replay.Checkpoint.Summary, "max EUR 50") {
		t.Fatalf("final response lost the checkpoint or its constraint: %v, %+v", out, replay.Checkpoint)
	}
}

func TestReviewCompactionWork(t *testing.T) {
	s, count := compactionReviewServer(t, func(req chatRequest, call int) string {
		return `{"constraints":["preserve the budget"]}`
	})
	store := conversation.NewMemory(conversation.MemoryOptions{})
	s.SetConversationStore(store)
	turns := make([]conversation.Turn, 40)
	for i := range turns {
		turns[i] = conversation.Turn{Input: "Older question", Output: strings.Repeat("Discussed. ", 400)}
	}
	parent := seedCompactionReplay(t, store, turns...)
	res := postResponse(s, responseBody(`,"previous_response_id":"`+parent+`"`))
	expectAnswerHTTP(t, res, http.StatusBadGateway, "compaction_failed", "")
	if *count != 8 {
		t.Fatalf("got %d provider calls, want eight summarizer calls", *count)
	}
	assertNoCompactionDescendant(t, store, res)
}

func TestReviewCompactionReservesAnswerTime(t *testing.T) {
	s, _ := compactionReviewServer(t, nil)
	s.timeout = 200 * time.Millisecond
	started := make(chan struct{}, 1)
	s.llm.http.Transport = compactionTransport(func(req *http.Request) (*http.Response, error) {
		defer req.Body.Close()
		started <- struct{}{}
		<-req.Context().Done()
		return nil, req.Context().Err()
	})
	store := conversation.NewMemory(conversation.MemoryOptions{})
	s.SetConversationStore(store)
	parent := seedCompactionReplay(t, store, conversation.Turn{Input: "Older question", Output: strings.Repeat("Discussed. ", 2000)})
	res := postResponse(s, responseBody(`,"previous_response_id":"`+parent+`"`))
	expectAnswerHTTP(t, res, http.StatusBadGateway, "compaction_failed", "")
	if len(started) != 1 {
		t.Fatal("wanted one summarizer call before the time reserve was reached")
	}
	assertNoCompactionDescendant(t, store, res)
}

func TestReviewOversizedContinuationMakesNoRecord(t *testing.T) {
	s, count := compactionReviewServer(t, nil)
	store := conversation.NewMemory(conversation.MemoryOptions{})
	s.SetConversationStore(store)
	parent := seedCompactionReplay(t, store, conversation.Turn{Input: "Older question"})
	instructions := strings.Repeat("words ", 3100)
	res := postResponse(s, responseBody(`,"previous_response_id":"`+parent+`","instructions":"`+instructions+`"`))
	if *count != 0 || res.Code != http.StatusBadGateway {
		t.Fatalf("wanted an HTTP error before calling the provider, got %d calls and HTTP %d: %s", *count, res.Code, res.Body)
	}
	assertNoCompactionDescendant(t, store, res)
}

func assertNoCompactionDescendant(t *testing.T, store conversation.ConversationStore, res *httptest.ResponseRecorder) {
	t.Helper()
	access := responseAccess(t.Context(), answerTestDomain)
	id := res.Header().Get("X-Gkg-Ask-Id")
	if _, err := store.Get(t.Context(), access, id); !errors.Is(err, conversation.ErrNotFound) {
		t.Fatalf("unexpected descendant %q: %v", id, err)
	}
}

func TestReviewWindowOutputReserveOnWire(t *testing.T) {
	for _, tc := range []struct {
		name      string
		window    int
		wantTools bool
	}{
		{name: "final", window: 13000},
		{name: "answer", window: 29000, wantTools: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, count := compactionReviewServer(t, func(req chatRequest, call int) string {
				if req.MaxTokens == nil || *req.MaxTokens != defaultResponseOutputTokens {
					t.Fatalf("want max_tokens=%d, got %v", defaultResponseOutputTokens, req.MaxTokens)
				}
				if got := len(req.Tools) > 0; got != tc.wantTools {
					t.Fatalf("tools present = %t, want %t", got, tc.wantTools)
				}
				return "An answer."
			})
			s.cfg.Agent.CompactTokens = 256000
			s.cfg.Agent.ContextWindowTokens = tc.window
			checkResponse(t, postResponse(s, responseBody("")))
			if *count != 1 {
				t.Fatalf("wanted one model request, got %d", *count)
			}
		})
	}
}

func TestReviewSQLiteReplayLimitPreemptsCompaction(t *testing.T) {
	s, count := compactionReviewServer(t, func(req chatRequest, call int) string {
		if strings.Contains(req.Messages[0].Content, "Summarize the conversation") {
			return `{"goals":["remember old details"]}`
		}
		return "I remember."
	})
	s.cfg.Agent.CompactTokens = 256000
	store, err := conversation.OpenSQLite(t.Context(), conversation.SQLiteOptions{
		Path: filepath.Join(t.TempDir(), "state.db"), ReplayMaxBytes: 1 << 20,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	s.SetConversationStore(conversation.NewCache(store, 64, 1<<20))
	turns := make([]conversation.Turn, 40)
	for i := range turns {
		turns[i] = conversation.Turn{Input: "Still remember the budget?", Output: strings.Repeat("Previously discussed. ", 1300)}
	}
	parent := seedCompactionReplay(t, store, turns...)
	res := postResponse(s, responseBody(`,"previous_response_id":"`+parent+`"`))
	if res.Code != http.StatusOK {
		t.Fatalf("1 MiB SQLite replay cap preempted 256k-token compaction: HTTP %d %s, provider calls=%d", res.Code, strings.TrimSpace(res.Body.String()), *count)
	}
}

func TestReviewSQLiteReplayLimitChecksScope(t *testing.T) {
	s, count := compactionReviewServer(t, nil)
	store, err := conversation.OpenSQLite(t.Context(), conversation.SQLiteOptions{
		Path: filepath.Join(t.TempDir(), "state.db"), ReplayMaxBytes: 1024,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	s.SetConversationStore(store)
	access := responseAccess(t.Context(), answerTestDomain)
	conv := conversation.Conversation{ID: compactionConversationID, Access: access}
	root := conversation.ResponseRecord{
		ID: "root", ConversationID: conv.ID, Access: access,
		Turn: conversation.Turn{Input: strings.Repeat("x", 2048)}, Rendered: json.RawMessage("{}"),
		AuthorizationScope: []string{answerTestDomain, "no-longer-in-scope"},
	}
	if err := store.Create(t.Context(), conv, root); err != nil {
		t.Fatal(err)
	}
	res := postResponse(s, responseBody(`,"previous_response_id":"root"`))
	expectAnswerHTTP(t, res, http.StatusNotFound, "response_not_found", "")
	if *count != 0 {
		t.Fatalf("out-of-scope ancestry was sent to the provider: %d calls", *count)
	}
}

func TestReviewCompactionWindowsKeepWholeTurns(t *testing.T) {
	s, _ := compactionReviewServer(t, nil)
	first := "Old question " + strings.Repeat("first ", 1000)
	second := "New question " + strings.Repeat("second ", 1000)
	third := "Latest question"
	source := first + second + third
	ends := []int{len(first), len(first + second), len(source)}
	req, end, err := s.responseSummaryWindow(source, 0, ends, "{}", 1000)
	if err != nil || end != len(first) || !strings.HasSuffix(req.Messages[1].Content, first) {
		t.Fatalf("first window split a whole turn: offset=%d, err=%v", end, err)
	}
	req, end, err = s.responseSummaryWindow(source, end, ends, "{}", 1000)
	if err != nil || end != len(source) || !strings.HasSuffix(req.Messages[1].Content, second+third) {
		t.Fatalf("second window did not pack the remaining turns: offset=%d, err=%v", end, err)
	}
}

func TestReviewCompactionMidWindowFailureAtomic(t *testing.T) {
	for _, timeout := range []bool{false, true} {
		name := "provider_error"
		if timeout {
			name = "timeout"
		}
		t.Run(name, func(t *testing.T) {
			s, count := compactionReviewServer(t, func(req chatRequest, call int) string {
				return `{"constraints":["preserve the budget"]}`
			})
			transport := s.llm.http.Transport
			s.llm.http.Transport = compactionTransport(func(req *http.Request) (*http.Response, error) {
				if *count == 0 {
					return transport.RoundTrip(req)
				}
				req.Body.Close()
				if timeout {
					return nil, context.DeadlineExceeded
				}
				return &http.Response{StatusCode: 400, Body: io.NopCloser(strings.NewReader("rejected")), Header: make(http.Header)}, nil
			})
			store := conversation.NewMemory(conversation.MemoryOptions{})
			s.SetConversationStore(store)
			parent := seedCompactionReplay(t, store, conversation.Turn{Input: "Old question", Output: strings.Repeat("Previously discussed. ", 1000)})
			res := postResponse(s, responseBody(`,"previous_response_id":"`+parent+`"`))
			if timeout {
				expectAnswerHTTP(t, res, http.StatusGatewayTimeout, "agent_timeout", "")
			} else {
				expectAnswerHTTP(t, res, http.StatusBadGateway, "compaction_failed", "")
			}
			if requireCompactionReplay(t, store, parent, 1).Checkpoint != nil {
				t.Fatal("failed compaction changed its parent")
			}
			access := responseAccess(t.Context(), answerTestDomain)
			if _, err := store.Get(t.Context(), access, res.Header().Get("X-Gkg-Ask-Id")); !errors.Is(err, conversation.ErrNotFound) {
				t.Fatalf("failed compaction saved a partial response: %v", err)
			}
		})
	}
}

func TestReviewSummaryProseBypassesLedger(t *testing.T) {
	s, _ := compactionReviewServer(t, nil)
	const invalidID = "shop.example:outside-the-ledger"
	_, encoded, err := s.validatedSummary(chatReply{
		Content: `{"goals":["Compare ` + invalidID + `"],"constraints":["max EUR 50"],"product_ids":["` + invalidID + `"]}`,
	}, nil, nil, 1000)
	if err != nil || strings.Contains(string(encoded), invalidID) || !strings.Contains(string(encoded), "max EUR 50") {
		t.Fatalf("want budget preserved and unvalidated ID removed: %s (%v)", encoded, err)
	}
}
