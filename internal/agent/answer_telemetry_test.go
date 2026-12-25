package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/alessiosavi/go-knowledge-graph/internal/config"
	"github.com/alessiosavi/go-knowledge-graph/internal/graph"
)

func TestAnswerEngineIncludesBothToolSchemas(t *testing.T) {
	logs := captureAskLogs(t)
	before, _ := newAnswerHTTPServer(t, answerJourneyStore(), 1, contentReply("One."), contentReply("Two."), contentReply("Three."))
	newServer := func() *Server {
		s := NewServer(before.cfg, nil, nil)
		s.store = before.store
		return s
	}
	settings := ProjectEvalSettings(before.cfg)
	plain, structured := modelTools[false], modelTools[true]
	t.Cleanup(func() { modelTools[false], modelTools[true] = plain, structured })

	changed := func(schema []byte) []byte {
		return bytes.Replace(schema, []byte("Search entity names"), []byte("Find entity names"), 1)
	}
	modelTools[false] = changed(plain)
	plainChanged := newServer()
	modelTools[false], modelTools[true] = plain, changed(structured)
	structuredChanged := newServer()
	modelTools[true] = structured
	for _, server := range []*Server{before, plainChanged, structuredChanged} {
		if !reflect.DeepEqual(ProjectEvalSettings(server.cfg), settings) {
			t.Fatal("tool schema change altered the shared legacy settings projection")
		}
		expectAnswerHTTP(t, postResponse(server, validResponseInput), 200, "", "")
	}
	rows := logRecords(t, logs.String(), "agent ask")
	for _, row := range rows[1:] {
		if row["engine"] == rows[0]["engine"] || row["tools_sha256"] == rows[0]["tools_sha256"] {
			t.Errorf("changed description shared the old engine or tool digest: %v", row["engine"])
		}
		if row["prompts_sha256"] != rows[0]["prompts_sha256"] {
			t.Error("changing a tool description changed the prompts digest")
		}
	}
}

func TestAnswerEngineCoversReadSettings(t *testing.T) {
	base := config.Config{Vocabulary: config.VocabularyConfig{Dir: t.TempDir()}}
	want := EngineForConfig(base).Digest
	if again := EngineForConfig(base).Digest; again != want {
		t.Fatalf("equal settings gave %s and %s", want, again)
	}
	staged := t.TempDir()
	if err := os.WriteFile(filepath.Join(staged, answerTestDomain+".json"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	seen := map[string]string{want: "base"}
	for name, change := range map[string]func(*config.Config){
		"text view":      func(c *config.Config) { c.Agent.AskView = true },
		"tool calls":     func(c *config.Config) { c.Agent.MaxToolCalls = 7 },
		"read timeout":   func(c *config.Config) { c.Limits.ReadTimeoutMS = 1234 },
		"passage vector": func(c *config.Config) { c.ChunkVectors.Mode = config.ChunkVectorsOn },
		"vocabulary":     func(c *config.Config) { c.Vocabulary.Dir = staged },
	} {
		changed := base
		change(&changed)
		digest := EngineForConfig(changed).Digest
		if other, ok := seen[digest]; ok {
			t.Errorf("%s has the engine digest of %s", name, other)
		}
		seen[digest] = name
		if !reflect.DeepEqual(ProjectEvalSettings(changed), ProjectEvalSettings(base)) {
			t.Errorf("%s altered the shared settings projection", name)
		}
	}
}

func TestAskViewCountsLeaveOutCards(t *testing.T) {
	logs := captureAskLogs(t)
	s, _ := newAnswerHTTPServer(t, answerJourneyStore(), 1, toolCallReply("search", "search", lampSearch), contentReply("Pick [["+lampA+"]] [[unknown-marker]]."))
	s.cfg.Agent.AskView = true
	expectAnswerHTTP(t, postAsk(t, s.AskHandler(), `{"question":"Fixture","domain":"`+answerTestDomain+`"}`), 200, "", "")
	counts := logRecords(t, logs.String(), "agent ask")[0]["counts"].(map[string]any)
	for _, name := range []string{"cards", "alternatives", "sources"} {
		if value, ok := counts[name]; ok {
			t.Errorf("text view reports %s = %v, but it projects none", name, value)
		}
	}
	if counts["first_search"] != "product" && counts["first_search"] != "mixed" {
		t.Errorf("counts = %v, want the search", counts)
	}
}

func TestAnswerCountsSkipClippedOpen(t *testing.T) {
	cfg := enabledCfg("https://model.example")
	cfg.Agent.ContextBudgetKB = 1
	s, _ := askInstructionServer(t, cfg, strings.Repeat("x", 10000), contentReply("unused"))
	var observation EvalObservation
	ctx := s.startAnswerTelemetry(WithEvalObservation(t.Context(), &observation))
	transcript := toolTranscript{bytes: s.contextBudgetBytes() - 2, limitToolResults: true}
	var call toolCall
	call.Function.Name, call.Function.Arguments = "get_chunks", askInstructionChunkCall.args
	visible, err := s.runToolBatch(ctx, []toolCall{call}, &transcript, nil)
	if err != nil || len(visible) != 1 || visible[0] != "{}" {
		t.Fatalf("fixture expects an empty tool reply: %v, %v", visible, err)
	}
	currentAnswerTelemetry(ctx).publish(ctx)
	if observation.Counts.OpenedPassages != 0 {
		t.Errorf("opened_passages = %d for a result that never reached the model", observation.Counts.OpenedPassages)
	}
}

func TestAnswerReportedProviderModel(t *testing.T) {
	for _, tc := range []struct {
		name, model, want string
	}{
		{"json", `"release_1/a:b-1.0"`, "release_1/a:b-1.0"},
		{"stream", `"stream-v2"`, "stream-v2"},
		{"mixed", `"first-v1"`, "mixed"},
		{"absent", "", "unknown"},
		{"hostile", `"model\n<secret>"`, "unknown"},
		{"malformed", `{"unexpected":"model"}`, "unknown"},
		{"oversize", `"` + strings.Repeat("x", 81) + `"`, "unknown"},
		{"credential", `"telemetry-canary-key"`, "unknown"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureAskLogs(t)
			var replies []stubResponse
			reply := contentReply("Final.")
			if tc.name == "mixed" {
				first := toolCallReply("c", "search", lampSearch)
				first.body = strings.Replace(first.body, "{", `{"model":`+tc.model+`,`, 1)
				replies = append(replies, first)
				reply.body = strings.Replace(reply.body, "{", `{"model":"second-v2",`, 1)
			} else if tc.model != "" {
				reply.body = strings.Replace(reply.body, "{", `{"model":`+tc.model+`,`, 1)
			}
			replies = append(replies, reply)
			s, stub := newAnswerHTTPServer(t, answerJourneyStore(), 1, replies...)
			if tc.name == "credential" {
				cfg := s.cfg
				cfg.Agent.APIKey = "telemetry-canary-key"
				s = NewEvalServer(cfg, nil, nil, WithEvalStore(s.store))
			}
			if tc.name == "stream" {
				s.cfg.Agent.Stream = true
				stub.withStream("data: "+reply.body+"\n\n", sseContent("Final."), sseDone)
				rr := doReq(t, s.AskHandler(), http.MethodPost, "/v1/agent/ask",
					`{"question":"Fixture","domain":"`+answerTestDomain+`"}`, map[string]string{"Accept": askSSE})
				expectAnswerHTTP(t, rr, 200, "", "")
			} else {
				expectAnswerHTTP(t, postResponse(s, validResponseInput), 200, "", "")
			}
			rows := logRecords(t, logs.String(), "agent ask")
			if len(rows) != 1 || rows[0]["provider_model"] != tc.want || rows[0]["outcome"] != "answered" {
				t.Fatalf("want reported model %q on a successful answer, got %v", tc.want, rows)
			}
			if strings.Contains(logs.String(), "telemetry-canary-key") {
				t.Fatal("configured credential leaked into the ask log")
			}
		})
	}
}

func TestAnswerToolCounts(t *testing.T) {
	for _, tc := range []struct {
		name, kind, first            string
		plain, titleMiss, titleError bool
		want                         map[string]int
	}{
		{"products only", "product", "product", false, false, false, map[string]int{"searches": 1, "listed_products": 3, "opened_products": 1, "cards": 1}},
		{"mixed", "", "mixed", false, false, false, map[string]int{"searches": 1, "listed_products": 3, "listed_passages": 1, "opened_products": 1, "cards": 1}},
		{"mixed plain", "auto", "mixed", true, false, false, map[string]int{"searches": 1, "listed_products": 3, "listed_passages": 1, "listed_other": 1}},
		{"title lookup failed", "product", "product", false, false, true, map[string]int{"searches": 1, "product_search_errors": 1}},
		{"no title match", "product", "product", false, true, false, map[string]int{"searches": 1, "product_searches_without_title_match": 1}},
		{"unknown and refused", "", "none", false, false, false, map[string]int{"unknown_tools": 1, "refused_tools": 2}},
		{"unknown in plain mode", "", "none", true, false, false, map[string]int{"unknown_tools": 1, "tool_errors": 1}},
		{"repeat open", "product", "product", false, false, false, map[string]int{"searches": 1, "listed_products": 3, "opened_products": 1, "opened_passages": 1, "cards": 1, "sources": 1}},
		{"entity unopenable", "entity", "entity", false, false, false, map[string]int{"searches": 1, "listed_other": 1, "listed_unopenable": 1}},
		{"chunk only", "chunk", "chunk", false, false, false, map[string]int{"searches": 1, "listed_passages": 1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureAskLogs(t)
			store := answerJourneyStoreWithChunks(responseChunkA, responseChunkB)
			store.chunks = []graph.ChunkSearchRow{{ID: responseChunkA, DocID: "doc-a", Text: "Lamp manual"}}
			store.entities = []graph.EntitySearchRow{{ID: "fixture-entity", Name: "Lamp"}}
			if tc.titleError || tc.titleMiss {
				store.products = func(context.Context, string, string, int) ([]graph.Product, error) {
					if tc.titleError {
						return nil, errors.New("fixture index unavailable")
					}
					return nil, nil
				}
			}
			calls := []scriptedCall{{"search", "search", `{"query":"lamps","kind":"` + tc.kind + `"}`}}
			final := "Fixture."
			if tc.want["cards"] > 0 {
				final += " Pick [[" + lampA + "]]."
			}
			switch tc.name {
			case "products only", "mixed":
				calls = append(calls, scriptedCall{"p1", "get_product", `{"id":"a"}`})
			case "unknown and refused":
				calls = []scriptedCall{{"u", "nonexistent", "{}"}, {"r", "get_entity", "{}"}}
			case "unknown in plain mode":
				calls = []scriptedCall{{"u", "nonexistent", "{}"}}
			case "repeat open":
				calls = append(calls, scriptedCall{"p1", "get_product", `{"id":"` + store.detail.ID + `"}`},
					scriptedCall{"p2", "get_product", `{"id":"` + store.detail.ID + `"}`},
					scriptedCall{"passage", "get_chunks", `{"ids":["` + responseChunkA + `"],"with_products":false}`})
				final += " As stated [[" + responseChunkA + "]]."
			}
			s, _ := newAnswerHTTPServer(t, store, 1, toolCallsReply(calls...), contentReply(final))
			if tc.plain {
				s.cfg.Agent.AskView = false
				expectAnswerHTTP(t, postAsk(t, s.AskHandler(), `{"question":"Fixture","domain":"`+answerTestDomain+`"}`), 200, "", "")
			} else {
				expectAnswerHTTP(t, postResponse(s, validResponseInput), 200, "", "")
			}
			rows := logRecords(t, logs.String(), "agent ask")
			got, _ := rows[0]["counts"].(map[string]any)
			fields := strings.Fields("searches listed_products listed_passages listed_other listed_unopenable product_searches_without_title_match product_search_errors opened_products opened_passages withheld_event_cards withheld_unopened_cards dropped_markers unknown_tools tool_errors refused_tools")
			if !tc.plain {
				fields = append(fields, "cards", "alternatives", "sources")
			}
			if len(got) != len(fields)+1 || got["first_search"] != tc.first {
				t.Fatalf("counts = %v, want first_search=%s and all numeric fields", got, tc.first)
			}
			for _, name := range fields {
				if got[name] != float64(tc.want[name]) {
					t.Errorf("%s = %v, want %d", name, got[name], tc.want[name])
				}
			}
		})
	}
}

func TestAnswerCountsListFittedHits(t *testing.T) {
	logs := captureAskLogs(t)
	store := answerJourneyStore()
	for i := range 100 {
		store.chunks = append(store.chunks, graph.ChunkSearchRow{
			ID: fmt.Sprintf("chunk-%d", i), DocID: "doc-a", Title: strings.Repeat("manual ", 300),
			Domain: answerTestDomain, Text: fmt.Sprintf("Fixture lamp manual section %d.", i),
		})
	}
	s, stub := newAnswerHTTPServer(t, store, 1,
		toolCallReply("search", "search", `{"query":"lamp","kind":"chunk","limit":100}`),
		contentReply("Fixture."),
	)
	expectAnswerHTTP(t, postResponse(s, validResponseInput), 200, "", "")
	var seen searchOut
	if err := json.Unmarshal([]byte(answerToolResults(t, stub, 1)["search"]), &seen); err != nil {
		t.Fatal(err)
	}
	if len(seen.Hits) == 0 || seen.HitsOmitted == 0 || len(seen.Hits)+seen.HitsOmitted != len(store.chunks) {
		t.Fatalf("fixture should exercise fitting: %d visible, %d omitted", len(seen.Hits), seen.HitsOmitted)
	}
	row := logRecords(t, logs.String(), "agent ask")[0]
	if got := row["counts"].(map[string]any)["listed_passages"]; got != float64(len(seen.Hits)) {
		t.Errorf("listed_passages = %v, model saw %d", got, len(seen.Hits))
	}
}
