package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/alessiosavi/go-knowledge-graph/internal/graph"
)

// Synthetic fixtures reproduce the two independent contexts without archiving
// customer documents, model traffic or catalogue records.
func terminologyStore() *answerHTTPStore {
	st := answerJourneyStore()
	st.chunks = []graph.ChunkSearchRow{
		{ID: "noise", Domain: "catalog", DocID: "other", Text: "Il colore rosso."},
		{ID: "chunk-a", Domain: "catalog", DocID: "doc-a", Text: "Anello rosso sul micromotore. Aumenta la velocità e riduce la coppia."},
		{ID: "copy", Domain: "catalog", DocID: "doc-a", Text: "Anello rosso sul micromotore. Aumenta la velocità e riduce la coppia."},
		{ID: "chunk-b", Domain: "catalog", DocID: "doc-b", Text: "L’anello rosso riguarda la tenuta del mandrino e la nebulizzazione."},
	}
	return st
}

func TestAnswerStructuredEvidenceParity(t *testing.T) {
	for _, structured := range []bool{false, true} {
		st := terminologyStore()
		s, stub := newAnswerHTTPServer(t, st, 3, toolCallReply("find", "search", `{"query":"rosso","kind":"product","limit":3}`), contentReply("1:5 ISO 25 NiTi [["+lampA+"]]"))
		var answer string
		if structured {
			r := performAnswerJourney(t, s, `{"question":"Anello rosso","domain":"catalog"}`)
			if len(r.Products) != 0 || len(r.Passages) != 2 {
				t.Errorf("products=%d passages=%d", len(r.Products), len(r.Passages))
			}
			answer = r.Summary
		} else {
			r, err := s.Ask(context.Background(), AskRequest{Question: "Anello rosso", Domain: "catalog"})
			if err != nil {
				t.Fatal(err)
			}
			answer = r.Answer
		}
		stub.srv.Close()
		if len(stub.requestBodies) != 2 {
			t.Fatal("unexpected turn count", len(stub.requestBodies))
		}
		var req chatRequest
		if err := json.Unmarshal(stub.requestBodies[1], &req); err != nil {
			t.Fatal(err)
		}
		visible := req.Messages[len(req.Messages)-1].Content
		for _, token := range []string{"micromotore", "mandrino"} {
			if strings.Count(visible, token) != 1 || !strings.Contains(answer, token) {
				t.Errorf("structured=%t missing %s in evidence or answer %q", structured, token, answer)
			}
		}
		if strings.Contains(answer, "1:5") || strings.Contains(answer, "ISO 25") || strings.Contains(answer, "NiTi") {
			t.Errorf("unsupported draft %q", answer)
		}
	}
}

func TestEvidenceSurvivesProductSaturation(t *testing.T) {
	st := terminologyStore()
	st.products = func(context.Context, string, string, int) ([]graph.Product, error) {
		var products []graph.Product
		for i := range 100 {
			products = append(products, graph.Product{ID: fmt.Sprint(i), Title: strings.Repeat("<&", 200), Brand: strings.Repeat("X", 100), Domain: "catalog"})
		}
		return products, nil
	}
	s := &Server{store: st}
	ctx := s.evidenceContext(withDomain(t.Context(), "catalog"), "Anello rosso", nil)
	v, err := s.toolSearch(ctx, json.RawMessage(`{"query":"rosso","kind":"product","limit":100}`))
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(v)
	out := v.(searchOut)
	c, _ := json.Marshal(out.Context)
	if len(b) > toolResultCap || len(c) > 4096 || len(out.Context) < 2 || out.Context[0].ID != "chunk-a" || out.Context[1].ID != "chunk-b" || len(out.Hits) == 0 || out.Context[0].Provenance == nil {
		t.Fatal(len(b), string(c))
	}
}

func TestSharedEvidenceConcurrentSearchReuse(t *testing.T) {
	st := terminologyStore()
	var calls atomic.Int32
	st.products = func(context.Context, string, string, int) ([]graph.Product, error) { calls.Add(1); return nil, nil }
	s := &Server{store: st}
	ctx := s.evidenceContext(withDomain(t.Context(), "catalog"), "Anello rosso", nil)
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			v, err := s.toolSearch(ctx, json.RawMessage(lampSearch))
			if err != nil || len(v.(searchOut).Context) == 0 {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if calls.Load() != 1 || st.chunkRead.Load() != 1 {
		t.Fatal(calls.Load(), st.chunkRead.Load())
	}
}

type faultStore struct {
	*answerHTTPStore
	read func(context.Context, string) ([]graph.ChunkSearchRow, error)
}

func (s *faultStore) ChunkTextSearchInWindow(ctx context.Context, q string, _ graph.Scope, _ int, _ graph.DateWindow) ([]graph.ChunkSearchRow, error) {
	return s.read(ctx, q)
}
func TestFollowUpUsesResolvedContext(t *testing.T) {
	st := &faultStore{answerHTTPStore: answerJourneyStore()}
	st.read = func(ctx context.Context, q string) ([]graph.ChunkSearchRow, error) {
		if !strings.Contains(q, st.cards.Cards[lampA].Title) || !strings.HasSuffix(q, "Weight?") || strings.Contains(q, "999") {
			t.Error(q)
		}
		return nil, nil
	}
	s := &Server{store: st}
	ctx := s.evidenceContext(withDomain(t.Context(), "catalog"), "Weight?", &answerLoopState{answerRun: answerRun{Seen: newSeenIndex()}, stores: []string{"shop.example"}, conversation: &AnswerContext{ProductIDs: []string{lampA}, History: []HistoryTurn{{Role: "assistant", Text: "999 kg"}}}})
	if _, err := s.toolSearch(ctx, json.RawMessage(lampSearch)); err != nil {
		t.Fatal(err)
	}
}
func TestOptionalRetrievalTimeoutPreservesExactResults(t *testing.T) {
	for _, failure := range []string{"rate limit", "timeout", "cancel"} {
		t.Run(failure, func(t *testing.T) {
			st := &faultStore{answerHTTPStore: answerJourneyStore()}
			st.read = func(ctx context.Context, q string) ([]graph.ChunkSearchRow, error) {
				if failure == "rate limit" {
					return nil, errors.New("rate limited")
				}
				<-ctx.Done()
				return nil, ctx.Err()
			}
			s := &Server{store: st}
			parent, cancel := context.WithCancel(t.Context())
			defer cancel()
			ctx := s.evidenceContext(withDomain(parent, "catalog"), "lamps", nil)
			if failure == "cancel" {
				cancel()
			}
			v, err := s.toolSearch(ctx, json.RawMessage(lampSearch))
			if failure == "cancel" {
				if !errors.Is(err, context.Canceled) {
					t.Fatal(err)
				}
				return
			}
			if err != nil || !v.(searchOut).Incomplete || v.(searchOut).Hits[0].ProductID != lampA {
				t.Fatal(v, err)
			}
		})
	}
}
