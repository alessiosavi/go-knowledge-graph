package agent

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/alessiosavi/go-knowledge-graph/internal/graph"
)

// OpenAI-compatible providers require content on every tool message, so a
// result clipped by the instruction budget still sends a placeholder.
func TestAskInstructionsToolMessageKeepsContentAtBudgetEdge(t *testing.T) {
	forAskViews(t, testAskInstructionsToolMessageKeepsContentAtBudgetEdge)
}

func testAskInstructionsToolMessageKeepsContentAtBudgetEdge(t *testing.T, view bool) {
	for _, route := range instructionAskRoutes {
		t.Run(route.name, func(t *testing.T) {
			cfg := enabledCfg("https://model.example")
			cfg.Agent.ContextBudgetKB = 1
			firstCall := askInstructionChunkCall
			laterCall := firstCall
			laterCall.id = "chunk-2"
			s, turns := askInstructionServer(t, cfg, "",
				toolCallsReply(firstCall), toolCallsReply(laterCall), contentReply("Desk lamp."))
			s.cfg.Agent.AskView = view
			ctx := withScope(t.Context(), graph.Exact("catalog"))
			baseResult, err := s.execTool(ctx, firstCall.name, json.RawMessage(firstCall.args))
			if err != nil {
				t.Fatal(err)
			}
			if view {
				baseResult = modelToolResult(baseResult)
			}
			base, err := json.Marshal(baseResult)
			if err != nil {
				t.Fatal(err)
			}
			instruction := strings.Repeat("x", 256)
			target := s.contextBudgetBytes() - len(instruction) - 1
			store := s.store.(askInstructionStore)
			store.chunkText = strings.Repeat("z", target-len(base))
			s.store = store
			permissive := s.llm.http.Transport
			var omitted json.RawMessage
			var attempts int
			s.llm.http.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
				attempts++
				body, err := io.ReadAll(r.Body)
				if err != nil {
					return nil, err
				}
				r.Body = io.NopCloser(bytes.NewReader(body))
				var wire struct {
					Messages []json.RawMessage `json:"messages"`
				}
				if err := json.Unmarshal(body, &wire); err != nil {
					return nil, err
				}
				for _, message := range wire.Messages {
					var fields struct {
						Role    string  `json:"role"`
						Content *string `json:"content"`
					}
					if err := json.Unmarshal(message, &fields); err != nil {
						return nil, err
					}
					if fields.Role == "tool" && fields.Content == nil {
						omitted = message
						return &http.Response{StatusCode: 400, Body: io.NopCloser(strings.NewReader(
							`{"error":{"message":"tool message requires content"}}`))}, nil
					}
				}
				return permissive.RoundTrip(r)
			})
			rr := route.post(t, s, instructionAskBody(t, instruction, "replace"))
			if len(*turns) < 2 || len((*turns)[1].Tools) == 0 {
				t.Fatalf("fixture did not reach second native tool turn: status=%d attempts=%d", rr.Code, attempts)
			}
			firstContent := (*turns)[1].Messages[len((*turns)[1].Messages)-1].Content
			if len(firstContent) != target {
				t.Fatalf("fixture left %d bytes, want one", s.contextBudgetBytes()-len(instruction)-len(firstContent))
			}
			if rr.Code != 200 || !strings.Contains(rr.Body.String(), "Desk lamp.") {
				t.Errorf("attempts=%d, omitted=%s, status=%d, bounded no-answer=%t, want provider's final answer",
					attempts, omitted, rr.Code, strings.Contains(rr.Body.String(), NoAnswerText))
			}
		})
	}
}
