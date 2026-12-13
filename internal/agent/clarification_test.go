package agent

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/alessiosavi/go-knowledge-graph/internal/conversation"
	"github.com/alessiosavi/go-knowledge-graph/internal/graph"
)

func TestResponsesClarifyProductConstraint(t *testing.T) {
	for _, stored := range []bool{false, true} {
		st := answerJourneyStoreWithChunks(responseChunkA, responseChunkB)
		st.chunks = []graph.ChunkSearchRow{
			{ID: responseChunkB, DocID: "doc-b", Domain: "catalog", Text: "Kit con anello in NiTi, sei pezzi."},
			{ID: responseChunkA, DocID: "doc-a", Domain: "catalog", Text: "Il micromotore con anello rosso aumenta la velocità."},
		}
		s, stub := newAnswerHTTPServer(t, st, 3,
			toolCallReply("one", "search", `{"query":"anello rosso","kind":"product"}`), contentReply("Lamp a [["+lampA+"]]"),
			toolCallReply("two", "search", `{"query":"micromotore","kind":"product"}`), contentReply("Lamp b [["+lampB+"]]"),
		)
		if stored {
			s.SetConversationStore(conversation.NewCache(conversation.NewMemory(conversation.MemoryOptions{}), 64, 1<<20))
		}
		const q = "Prodotti con anello rosso"
		first := checkResponse(t, postResponse(s, `{"input":"`+q+`","domain":"catalog","include":["all"]}`))
		var text string
		if err := json.Unmarshal(first["output_text"], &text); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(text, "NiTi") || !strings.Contains(text, "anello rosso") || !strings.Contains(text, "prodotto") || string(first["products"]) != "[]" {
			t.Errorf("first %q products %s", text, first["products"])
		}
		st.chunks[0].Text = "Il micromotore con anello blu mantiene la velocità."
		st.chunks = append(st.chunks, graph.ChunkSearchRow{ID: "noise", Domain: "catalog", DocID: "noise", Text: "Micromotore cordless."})
		body := map[string]any{"input": "micromotore", "domain": "catalog", "include": []string{"all"}}
		if stored {
			body["previous_response_id"] = first["id"]
		} else {
			body["store"] = false
			body["context"] = &AnswerContext{History: []HistoryTurn{{Role: "user", Text: q}, {Role: "assistant", Text: text}}}
		}
		second := checkResponse(t, postResponse(s, answerJSON(t, body)))
		stub.srv.Close()
		got := string(second["output_text"])
		if strings.Contains(got, "blu") || strings.Contains(got, "cordless") || !strings.Contains(got, "anello rosso") || strings.Contains(got, "A quale") || strings.Contains(got, "?") || string(second["products"]) != "[]" || !strings.Contains(string(second["passages"]), responseChunkA) || len(stub.requestBodies) != 4 {
			t.Errorf("stored=%v reply %s passages %s", stored, got, second["passages"])
		}
	}
}

func TestConstraintCardsRequireMatchingRelease(t *testing.T) {
	for _, tc := range []struct {
		name, value    string
		conflict, want bool
	}{
		{"exact", "red ring", false, true}, {"colour only", "red", false, false}, {"conflicting", "red ring", true, false}, {"different", "blue ring", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := answerJourneyStoreWithChunks(responseChunkA, responseChunkB)
			f := answerEvidence("pattern", tc.value)
			f.Conflict = tc.conflict
			st.detail.Features = []graph.ProductEvidence{f}
			card := st.cards.Cards[lampA]
			card.Features = st.detail.Features
			st.cards.Cards[lampA] = card
			st.chunks = []graph.ChunkSearchRow{{ID: responseChunkA, DocID: "doc-a", Domain: "catalog", Text: "A red ring identifies this family."}}
			s, stub := newAnswerHTTPServer(t, st, 3, toolCallsReply(scriptedCall{"search", "search", lampSearch}, scriptedCall{"open", "get_product", `{"id":"a"}`}), contentReply("Lamp a [["+lampA+"]]"))
			defer stub.srv.Close()
			r := checkResponse(t, postResponse(s, `{"input":"Products with red ring","domain":"catalog","include":["all"]}`))
			if strings.Contains(string(r["products"]), lampA) != tc.want || (tc.want && !strings.Contains(string(r["output_text"]), "Lamp a")) {
				t.Fatalf("text %s products %s", r["output_text"], r["products"])
			}
		})
	}
}

func TestClarificationRequiresFreshSupport(t *testing.T) {
	const prior = "Products with silver pulse"
	const answer = "A silver pulse on the dial is a fault. " + clarifyEN
	for _, tc := range []struct {
		q, out   string
		selected []string
		want     bool
	}{
		{"dial", answer, nil, true}, {"dial", "Prior statement.", nil, false},
		{"dial", answer, []string{lampA}, false}, {"unrelated", answer, nil, false},
		{"dial?", answer, nil, false}, {"new topic", answer, nil, false},
	} {
		c := &AnswerContext{History: []HistoryTurn{{Role: "user", Text: prior}, {Role: "assistant", Text: tc.out}}, ProductIDs: tc.selected}
		state := &answerLoopState{conversation: c, answerRun: answerRun{Seen: newSeenIndex()}}
		srv := &Server{store: answerJourneyStore()}
		ctx := srv.evidenceContext(withDomain(t.Context(), "catalog"), tc.q, state)
		e := evidenceFor(ctx)
		if (len(e.seen.constraint.qualifier) > 0) != tc.want {
			t.Fatal(tc)
		}
		if !tc.want {
			continue
		}
		if got := e.resolved(); got != "silver pulse dial" {
			t.Fatal(got)
		}
		for i, text := range []string{"Blue pulse on the dial.", "A silver pulse. Other devices have a dial."} {
			e.seen.evidenceHit(searchHitOut{ID: string(rune('a' + i)), Kind: "chunk", DocumentID: "doc", Snippet: &text})
		}
		if got := e.validate(ctx, "The dial is a fault.", true); len(e.seen.direct) != 0 || strings.Contains(got, "fault") || strings.Contains(got, "[[") || strings.Contains(got, "?") {
			t.Fatal(got)
		}
	}
}

func TestClarificationOverlappingWindows(t *testing.T) {
	s := newSeenIndex()
	s.constraint = requestedConstraint("Products with silver pulse")
	for i, text := range []string{"dial has a silver pulse.", "This dial has a silver pulse.", "This dial has a silver pulse.", "A silver pulse is a fault."} {
		s.evidenceHit(searchHitOut{ID: string(rune('a' + i)), Kind: "chunk", DocumentID: "doc", Snippet: &text})
	}
	if got := strings.Join(s.fallbackPassages(nil), ","); got != "b,d" {
		t.Fatal(got)
	}
}

func TestResponsesExactTitleWithOtherEvidence(t *testing.T) {
	for _, draft := range []string{"Lamp a [[" + lampA + "]] weighs 997 kg.", "I found a product."} {
		st := answerJourneyStoreWithChunks(responseChunkA, responseChunkB)
		st.chunks = []graph.ChunkSearchRow{{ID: responseChunkA, DocID: "doc-a", Domain: "catalog", Text: "Lamp A appears in our spring catalogue."}, {ID: responseChunkB, DocID: "doc-b", Domain: "catalog", Text: "Do not confuse Lamp A with other models."}}
		s, stub := newAnswerHTTPServer(t, st, 3, toolCallsReply(scriptedCall{"search", "search", lampSearch}, scriptedCall{"open", "get_product", `{"id":"a"}`}), contentReply(draft))
		defer stub.srv.Close()
		r := checkResponse(t, postResponse(s, `{"input":"Lamp A","domain":"catalog","include":["all"]}`))
		if text := string(r["output_text"]); !strings.Contains(string(r["products"]), lampA) || !strings.EqualFold(strings.Trim(text, "\" "), "Lamp A") {
			t.Fatalf("answer %s products %.120s", text, r["products"])
		}
	}
}

func TestExactTitleDoesNotRecoverAmbiguousOrUnverifiedCard(t *testing.T) {
	for _, tc := range []string{"coverage", "collision", "pending", "unopened", "partial", "model", "variant", "clipped", "malformed", "clarify", "empty", "caller"} {
		t.Run(tc, func(t *testing.T) {
			s := newSeenIndex()
			e := &requestEvidence{seen: s}
			s.rawQuestion = "Alpha-7"
			if tc == "partial" {
				s.rawQuestion = "Alpha-7 with silver pulse"
			}
			if tc == "model" {
				s.rawQuestion = "Alpha 7"
			}
			s.question = terms(s.rawQuestion)
			p := productDetailOut{ProductDetailWithMentions: answerJourneyStore().detail}
			p.Title = "Alpha-7"
			if tc == "variant" {
				p.SelectedVariant = "x"
			}
			hits := []searchHitOut{{Kind: "product", Match: "meaning", ProductID: lampA, Title: p.Title}}
			if tc == "collision" {
				hits = append(hits, searchHitOut{Kind: "product", Match: "title", ProductID: lampB, Title: "ALPHA-7"})
			}
			if tc == "pending" {
				hits[0].Ambiguous = true
			}
			s.record("search", searchOut{Hits: hits, independent: true, Incomplete: tc == "coverage"})
			if tc != "unopened" {
				s.record("get_product", p)
			}
			e.clipped = tc == "clipped"
			e.customInstructions = tc == "caller"
			draft := "Alpha-7 [[" + lampA + "]]"
			switch tc {
			case "malformed":
				draft = `{"evidence_sections":`
			case "clarify":
				draft = `{"evidence_sections":[],"clarify":true}`
			case "empty":
				draft = ""
			}
			if text := e.validate(t.Context(), draft, true); strings.Contains(text, "[[") {
				t.Fatal(text)
			}
		})
	}
}
