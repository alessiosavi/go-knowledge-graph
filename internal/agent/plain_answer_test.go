package agent

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"testing/iotest"
	"unicode/utf8"

	"github.com/alessiosavi/go-knowledge-graph/internal/graph"
)

const plainFixtureID = "0123456789abcdef0123456789abcdef"

func TestPlainAnswerProjection(t *testing.T) {
	const productID = "dentalica.com:4611686018427388053"
	const chunkID = plainFixtureID + "-c12"
	const url = "https://shop.example/guides/" + chunkID + "?q=" + productID
	const fence = "```json\n  {\"id\": \"" + plainFixtureID + "\", \"example\": \"[[" + chunkID + "]]\"}\n```"
	const indented = "    return lookup()  \n    " + chunkID
	evidence := []EvidenceItem{
		{Tool: "get_product", Result: json.RawMessage(`{"id":"` + plainFixtureID + `","product_id":"` + productID + `","features":[{"feature":{"id":"height"}}]}`)},
		{Tool: "get_chunks", Arguments: json.RawMessage(`{"ids":["` + chunkID + `"]}`), Result: json.RawMessage(`{"chunks":[{"doc_id":"guide-document","id":"guide-passage"}]}`)},
	}
	for _, tc := range []struct{ name, input, want string }{
		{"reported answer", "**MinutenSpray-classic** (`" + productID + "`)", "**MinutenSpray-classic**"},
		{"Italian punctuation", "È  disponibile (`" + productID + "`) : sì [[" + plainFixtureID + "]] , certo !", "È disponibile: sì, certo!"},
		{"bare ids", "Vedi ( " + chunkID + " ) e " + productID + ", oppure `" + plainFixtureID + "` il manuale.", "Vedi e, oppure il manuale."},
		{"backticked marker", "Leggi la scheda (`[[" + productID + "]]`).", "Leggi la scheda."},
		{"result ids", "Leggi ([[guide-document]]) oppure (guide-passage).", "Leggi oppure."},
		{"url", "[Manuale](" + url + ") o `" + url + "`.", "[Manuale](" + url + ") o `" + url + "`."},
		{"relative destinations", "[Guida](" + chunkID + ") ![Fig.](" + chunkID + ")\n\n[ref]: " + chunkID, "[Guida](" + chunkID + ") ![Fig.](" + chunkID + ")\n\n[ref]: " + chunkID},
		{"code and JSON", "Esempio:\n\n" + fence + "\n\n{\"ok\": true}", "Esempio:\n\n" + fence + "\n\n{\"ok\": true}"},
		{"indented code", indented + "\n\nVedi (" + chunkID + ").", indented + "\n\nVedi."},
		{"quoted code", "> ```text\n> " + chunkID + "\n> ```\n\nVedi " + chunkID + ".", "> ```text\n> " + chunkID + "\n> ```\n\nVedi."},
		{"ratio", "Rapporto 1:10 (in volume).", "Rapporto 1:10 (in volume)."},
		{"SKU port and feature", "Codice `iso:1234` su host:8080, height.", "Codice `iso:1234` su host:8080, height."},
		{"unknown IDs and markers", "shop.example:342 [[unknown]] [[" + chunkID + "-extra]] " + chunkID + "x", "shop.example:342 [[unknown]] [[" + chunkID + "-extra]] " + chunkID + "x"},
		{"hard break", "Prima riga  \nSeconda riga (" + chunkID + ").\n\n- Prima\n  - Seconda", "Prima riga  \nSeconda riga.\n\n- Prima\n  - Seconda"},
		{"table and em dash", "|passaggio|\n|-|\n|" + chunkID + "|\n\nVedi " + chunkID + "—il manuale.", "|passaggio|\n|-|\n||\n\nVedi —il manuale."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := answerResponse(tc.input, evidence, 0).Answer; got != tc.want {
				t.Errorf("answer = %q, want %q", got, tc.want)
			}
			if got := answerResponse(tc.want, evidence, 0).Answer; got != tc.want {
				t.Errorf("projecting again changed %q to %q", tc.want, got)
			}
		})
	}
}

func TestAnswerResponseTrimsProjectedAnswer(t *testing.T) {
	if got := answerResponse("\n\nAnswer.\n  ", nil, 1).Answer; got != "Answer." {
		t.Fatalf("answer = %q, want trimmed %q", got, "Answer.")
	}
	if got := answerResponse(" \n\t", nil, 1).Answer; got != NoAnswerText {
		t.Fatalf("blank answer = %q, want NoAnswerText", got)
	}
}

func TestPlainAnswerProjectionLarge(t *testing.T) {
	const size = 1 << 20
	evidence := []EvidenceItem{{Tool: "get_chunks", Arguments: json.RawMessage(`{"ids":["` + plainFixtureID + `"]}`)}}
	for _, token := range []string{"x", " ", "("} {
		t.Run(token, func(t *testing.T) {
			body := "answer" + strings.Repeat(token, size) + " ends"
			if token == " " {
				body = "answer ends"
			}
			input := "See (" + plainFixtureID + "). " + "answer" + strings.Repeat(token, size) + " ends"
			want := "See. " + body
			if got := answerResponse(input, evidence, 0).Answer; got != want {
				t.Fatalf("answer length = %d, want %d", len(got), len(want))
			}
		})
	}
}

func BenchmarkPlainAnswerProjection(b *testing.B) {
	for _, size := range []struct {
		name  string
		bytes int
	}{{"128KiB", 128 << 10}, {"1MiB", 1 << 20}} {
		b.Run(size.name, func(b *testing.B) {
			answer := strings.Repeat("x", size.bytes) + " (" + plainFixtureID + ")."
			ids := map[string]bool{plainFixtureID: true}
			b.SetBytes(int64(len(answer)))
			b.ReportAllocs()
			for b.Loop() {
				projectPlainAnswer(answer, ids)
			}
		})
	}
}

func TestPlainAskStreamProjectionAndLabels(t *testing.T) {
	forAskViews(t, testPlainAskStreamProjectionAndLabels)
}

func testPlainAskStreamProjectionAndLabels(t *testing.T, view bool) {
	cfg := enabledCfg("https://model.example")
	cfg.Agent.Stream = true
	cfg.Agent.MaxCallsPerStep = 1
	s := NewServer(cfg, nil, nil)
	s.cfg.Agent.AskView = view
	turns := []string{
		strings.Join([]string{sseContent(`{"status":"reading","tool":"get_product"}`), sseTool(0, "c1", "get_product", `{"product_id":"dentalica.com:4611686018427388053"}`), sseTool(1, "c2", "get_chunks", `{"ids":["`+plainFixtureID+`-c2"]}`), sseFinish("tool_calls"), sseDone}, ""),
		strings.Join([]string{
			sseContent("````text\n```\n"), sseContent("```"), sseContent("`\n\n"),
			sseContent("**MinutenSpray-classic** ["), sseContent("[dentalica.com:4611686018427388053]"), sseContent("] (`dentalica."),
			sseContent("com:4611686018427388053`) , vedi " + plainFixtureID[:16]), sseContent(plainFixtureID[16:] + "-c"), sseContent("2 il manuale. È disponibile 🌱."),
			sseFinish("stop"), sseDone,
		}, ""),
	}
	s.llm.http.Transport = roundTripFunc(func(*http.Request) (*http.Response, error) {
		if len(turns) == 0 {
			t.Error("unexpected model request")
			return &http.Response{StatusCode: 500, Body: io.NopCloser(strings.NewReader(""))}, nil
		}
		body := turns[0]
		turns = turns[1:]
		return &http.Response{StatusCode: 200, Body: io.NopCloser(iotest.OneByteReader(strings.NewReader(body)))}, nil
	})
	var delta struct{ Text string }
	var eventNames []string
	var done AskResponse
	type streamedTool struct {
		Name, Label string
		Arguments   json.RawMessage
	}
	var tools []streamedTool
	for _, event := range parseSSE(t, postStream(t, s.AskHandler(), "Read the product").Body.String()) {
		eventNames = append(eventNames, event.name)
		switch event.name {
		case "comment":
			if event.data != "connected" {
				t.Errorf("unexpected SSE comment: %q", event.data)
			}
		case "status":
			// The frame order is checked below.
		case "tool":
			var payload streamedTool
			if err := json.Unmarshal([]byte(event.data), &payload); err != nil {
				t.Fatal(err)
			}
			tools = append(tools, payload)
		case "delta":
			if err := json.Unmarshal([]byte(event.data), &delta); err != nil {
				t.Fatal(err)
			}
		case "done":
			if err := json.Unmarshal([]byte(event.data), &done); err != nil {
				t.Fatal(err)
			}
		default:
			t.Errorf("unexpected event: %+v", event)
		}
	}
	if !slices.Equal(eventNames, []string{"comment", "status", "tool", "tool", "delta", "done"}) {
		t.Errorf("events = %v, want comment, status, tool, tool, delta, done", eventNames)
	}
	if len(tools) != 2 || tools[0].Name != "get_product" || tools[0].Label != "Reading a product" || string(tools[0].Arguments) != `{"product_id":"dentalica.com:4611686018427388053"}` || tools[1].Label != "Skipped (limit reached)" {
		t.Errorf("tool events = %+v", tools)
	}
	const want = "````text\n```\n````\n\n**MinutenSpray-classic**, vedi il manuale. È disponibile 🌱."
	if delta.Text != want || done.Answer != want || done.AnswerHTML != "<pre><code class=\"language-text\">```\n</code></pre>\n<p><strong>MinutenSpray-classic</strong>, vedi il manuale. È disponibile 🌱.</p>\n" {
		t.Errorf("delta = %q, done answer = %q, HTML = %q", delta.Text, done.Answer, done.AnswerHTML)
	}
}

type plainChunkStore struct{ graphStore }

func (plainChunkStore) ResolveScope(_ context.Context, slug string) (graph.Scope, error) {
	return graph.Exact(slug), nil
}

func (plainChunkStore) ChunkNeighbourhood(_ context.Context, id string, _ int) (graph.Chunk, []graph.Chunk, error) {
	return graph.Chunk{ID: id, DocID: plainFixtureID, Text: "Il manuale prescrive 200 g.", DocumentTitle: "Manuale d’uso " + strings.Repeat("界", 800)}, nil, nil
}

func TestPlainAskChunkCitationContext(t *testing.T) {
	forAskViews(t, testPlainAskChunkCitationContext)
}

func testPlainAskChunkCitationContext(t *testing.T, view bool) {
	s := NewServer(enabledCfg("https://model.example"), nil, nil)
	s.cfg.Agent.AskView = view
	s.store = plainChunkStore{}
	turns := []string{
		toolCallReply("chunks", "get_chunks", `{"ids":["`+plainFixtureID+`-c0"],"with_products":false}`).body,
		contentReply("Il manuale prescrive 200 g.").body,
	}
	s.llm.http.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if len(turns) == 1 {
			var sent chatRequest
			if err := json.NewDecoder(r.Body).Decode(&sent); err != nil {
				return nil, err
			}
			var received struct {
				Chunks []struct {
					Title string `json:"document_title"`
				}
			}
			for _, m := range sent.Messages {
				if m.Role == "tool" {
					if err := json.Unmarshal([]byte(m.Content), &received); err != nil {
						return nil, err
					}
				}
			}
			if len(received.Chunks) != 1 {
				t.Errorf("provider got %d chunks, want one", len(received.Chunks))
			} else if title := received.Chunks[0].Title; view {
				if title != "" {
					t.Error("display title leaked to the provider")
				}
			} else if !strings.HasPrefix(title, "Manuale d’uso ") || len(title) > 512 || !utf8.ValidString(title) {
				t.Errorf("provider got invalid title %q (%d bytes)", title, len(title))
			}
		}
		body := turns[0]
		turns = turns[1:]
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
	})
	reply := postAsk(t, s.AskHandler(), `{"question":"Leggi il passaggio appena citato"}`)
	if reply.Code != 200 {
		t.Fatal(reply.Body.String())
	}
}

func TestPlainAnswerKeepsEntityKeyWords(t *testing.T) {
	evidence := []EvidenceItem{{Tool: "get_entity", Arguments: json.RawMessage(`{"id":"warranty"}`), Result: json.RawMessage(`{"id":"` + plainFixtureID + `","name":"Warranty"}`)}}
	const answer = "The warranty covers two years."
	if got := projectPlainAnswer(answer, plainAnswerIDs(evidence)); got != answer {
		t.Fatalf("projection = %q, want %q", got, answer)
	}
}

func TestToolLabelTruncatesLongQuery(t *testing.T) {
	query := strings.Repeat("è", 300)
	label := toolLabel("search", `{"query":"`+query+`"}`, false)
	if !utf8.ValidString(label) || utf8.RuneCountInString(label) > utf8.RuneCountInString("Searching the catalogue: ")+121 {
		t.Fatalf("label not truncated rune-safely: %d runes", utf8.RuneCountInString(label))
	}
}

func TestPlainAnswerRemovesGraphIDPassedToGetEntity(t *testing.T) {
	evidence := []EvidenceItem{{Tool: "get_entity", Arguments: json.RawMessage(`{"id":"` + plainFixtureID + `"}`), Result: json.RawMessage(`{"error":"entity not found"}`)}}
	if got := projectPlainAnswer("See (`"+plainFixtureID+"`).", plainAnswerIDs(evidence)); strings.Contains(got, plainFixtureID) {
		t.Fatalf("projection kept the graph id: %q", got)
	}
}
