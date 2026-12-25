package agent

import (
	"bytes"
	"encoding/json"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/alessiosavi/go-knowledge-graph/internal/conversation"
)

const termJourneyMarkDrive = "Three drives: A [[" + lampA + "]], B [[" + lampB + "]], E [[shop.example:e]]."
const termJourneyAskBack = "1. A drive. 2. A gauge. Which meaning do you want?"

func TestTermJourneyProof(t *testing.T) {
	s, stub, sim, startup := newTermStepServer(t, contentReply(termJourneyAskBack),
		contentReply(termJourneyMarkDrive+" Sources [["+termJourneyChunkB+"]] [["+termJourneyChunkA+"]]."),
		contentReply(termJourneyNote+" "+termJourneyMarkDrive),
		toolCallsReply(
			scriptedCall{"ordinary", "search", lampSearch},
			scriptedCall{"open", "get_product", `{"id":"c"}`},
		),
		contentReply("A protective sleeve [["+lampC+"]]."))
	s.SetVocabulary(startup)
	store := conversation.NewMemory(conversation.MemoryOptions{})
	s.SetConversationStore(store)
	previous := ""
	for i, row := range []struct {
		input string
		cards []string
	}{
		{termJourneyPhrase, nil},
		{"I mean the drive", []string{lampA, lampB, "shop.example:e"}},
		{"What about motors?", []string{lampA, lampB, "shop.example:e"}},
		{"Show protective sleeves", []string{lampC}},
	} {
		fields := map[string]any{"input": row.input}
		if previous != "" {
			fields["previous_response_id"] = previous
		}
		out := checkResponse(t, termPost(s, t.Context(), fields))
		assertTermCards(t, out, row.cards)
		previous = responseID(t, out)
		if i == 0 && len(termResponsePassages(t, out)) != 2 {
			t.Fatal("stored ASK has no passage context")
		}
		if i == 1 {
			passages := termResponsePassages(t, out)
			if len(passages) != 1 || passages[0].ChunkID != termJourneyChunkA {
				t.Fatalf("replayed sibling passage leaked into this turn: %+v", passages)
			}
		}
	}
	stub.srv.Close()
	if len(stub.requests) != 5 || sim.passReads != 6 {
		t.Fatalf("provider calls=%d, verification reads=%d", len(stub.requests), sim.passReads)
	}
	for i, want := range []string{"can mean", termJourneyDrive, termJourneyNote, "", ""} {
		system := requestMessages(t, stub.requests[i])[0]["content"].(string)
		if want == "" && strings.Contains(system, "«"+termJourneyPhrase+"»") || !strings.Contains(system, want) {
			t.Errorf("turn %d has wrong term rule", i+1)
		}
	}
}

func TestTermJourneyG5WebUI(t *testing.T) {
	s, stub, sim, startup := newTermStepServer(t, contentReply(termJourneyAskBack),
		contentReply(termJourneyNote+" "+termJourneyMarkDrive), contentReply(termJourneyMarkDrive),
		contentReply(termJourneyNote+" "+termJourneyMarkDrive))
	s.SetVocabulary(startup)
	var history []HistoryTurn
	for i, row := range []struct {
		input, query string
		cards        []string
	}{
		{"Show the " + termJourneyPhrase, "", nil},
		{"I mean drives and motors", "I mean drives and motors geared drive", []string{lampA, lampB, "shop.example:e"}},
		{"Which " + termJourneyPhrase + " products are there?", "geared drive", []string{lampA, lampB, "shop.example:e"}},
		{"Please show the drives with their motors", "Please show the drives with their motors geared drive", []string{lampA, lampB, "shop.example:e"}},
	} {
		// The production web UI sends the previous cleaned user/assistant
		// pairs, with at most six entries, clipped to 1000 runes each.
		out := checkResponse(t, termPost(s, t.Context(), map[string]any{"input": row.input, "store": false,
			"context": AnswerContext{History: slices.Clone(history)}}))
		assertTermCards(t, out, row.cards)
		if i == 0 && len(termResponsePassages(t, out)) != 2 {
			t.Fatal("G5 ASK has no passage context")
		}
		if sim.query != row.query {
			t.Errorf("turn %d query=%q, want %q", i+1, sim.query, row.query)
		}
		var reply string
		if err := json.Unmarshal(out["output_text"], &reply); err != nil {
			t.Fatal(err)
		}
		history = append(history, HistoryTurn{Role: "user", Text: row.input}, HistoryTurn{Role: "assistant", Text: reply})
	}
	stub.srv.Close()
	if len(stub.requests) != 4 {
		t.Fatalf("provider calls=%d", len(stub.requests))
	}
	for i, want := range []string{"can mean", termJourneyNote, termJourneyDrive, termJourneyNote} {
		system := requestMessages(t, stub.requests[i])[0]["content"].(string)
		if !strings.Contains(system, want) || i > 0 && strings.Contains(system, "can mean") {
			t.Errorf("turn %d has wrong rule", i+1)
		}
	}
}

func TestTermJourneyG5NegativeParity(t *testing.T) {
	run := func(active bool) [][]byte {
		s, stub, sim, startup := newTermStepServer(t,
			toolCallsReply(
				scriptedCall{"ordinary", "search", lampSearch},
				scriptedCall{"open", "get_product", `{"id":"a"}`},
			),
			contentReply("A bench drive [["+lampA+"]]."))
		if active {
			s.SetVocabulary(startup)
		}
		out := checkResponse(t, termPost(s, t.Context(), map[string]any{"input": "Do you have 7:3 drives?", "store": false}))
		assertTermCards(t, out, []string{lampA})
		stub.srv.Close()
		if sim.passReads != 0 || len(stub.requestBodies) != 2 {
			t.Fatalf("verification reads=%d, provider calls=%d", sim.passReads, len(stub.requestBodies))
		}
		return stub.requestBodies
	}
	if !slices.EqualFunc(run(false), run(true), bytes.Equal) {
		t.Fatal("G5 negative control changed provider bytes")
	}
}

func TestTermCommerceV2Contract(t *testing.T) {
	for _, row := range []struct {
		name, input, reply string
		cards              []string
		passages           int
	}{
		{"ask", termJourneyPhrase, termJourneyAskBack, nil, 2},
		{"resolved", "I mean the drive", termJourneyMarkDrive + " See [[" + termJourneyChunkA + "]].", []string{lampA, lampB, "shop.example:e"}, 1},
		{"retrieval_failed", termJourneyPhrase, "The catalogue and store documents could not be checked now.", nil, 0},
	} {
		t.Run(row.name, func(t *testing.T) {
			raw, err := os.ReadFile("testdata/term_commerce_v2_request.json")
			if err != nil {
				t.Fatal(err)
			}
			var req map[string]any
			if err := json.Unmarshal(raw, &req); err != nil {
				t.Fatal(err)
			}
			req["input"] = row.input
			if row.name != "resolved" {
				delete(req, "context")
			}
			s, _, _, startup := newTermStepServer(t, contentReply(row.reply))
			s.SetVocabulary(startup)
			if row.name == "retrieval_failed" {
				s.timeout = 3500 * time.Millisecond
			}
			out := checkResponse(t, termPost(s, t.Context(), req))
			assertTermCards(t, out, row.cards)
			if got := termResponsePassages(t, out); len(got) != row.passages {
				t.Fatalf("contract passages=%v, want %d", got, row.passages)
			}
			checkResponseGolden(t, "term_commerce_v2_"+row.name, out)
		})
	}
}
