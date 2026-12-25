package agent

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/alessiosavi/go-knowledge-graph/internal/chunkread"
	"github.com/alessiosavi/go-knowledge-graph/internal/obs"
)

type answerTelemetryKey struct{}

type answerTelemetry struct {
	engine   obs.AgentEngine
	counts   obs.AgentCounts
	model    reportedModel
	products map[string]struct{}
	passages map[string]struct{}
}

func (s *Server) startAnswerTelemetry(ctx context.Context) context.Context {
	if evalObservation(ctx) == nil && !obs.AgentAsk(ctx).Enabled() {
		return ctx
	}
	telemetry := &answerTelemetry{engine: s.engine, counts: obs.AgentCounts{FirstSearch: "none"}}
	ctx = context.WithValue(ctx, answerTelemetryKey{}, telemetry)
	telemetry.publish(ctx)
	return ctx
}

func currentAnswerTelemetry(ctx context.Context) *answerTelemetry {
	t, _ := ctx.Value(answerTelemetryKey{}).(*answerTelemetry)
	return t
}

func (t *answerTelemetry) publish(ctx context.Context) {
	t.engine.ProviderModel = t.model.value()
	obs.AgentAsk(ctx).AnswerTelemetry(t.engine, t.counts)
	if o := evalObservation(ctx); o != nil {
		o.Counts = t.counts
		o.ProviderModel = t.engine.ProviderModel
	}
}

func recordAnswerProjection(ctx context.Context, cards, alternatives, sources, dropped int) {
	if t := currentAnswerTelemetry(ctx); t != nil {
		t.counts.Cards, t.counts.Alternatives, t.counts.Sources = new(cards), new(alternatives), new(sources)
		recordDroppedMarkers(ctx, dropped)
	}
}

func recordWithheldEventCards(ctx context.Context, withheld int) {
	if t := currentAnswerTelemetry(ctx); t != nil {
		t.counts.WithheldEventCards = withheld
		t.publish(ctx)
	}
}

func recordWithheldUnopenedCards(ctx context.Context, withheld int) {
	if t := currentAnswerTelemetry(ctx); t != nil {
		t.counts.WithheldUnopenedCards = withheld
		t.publish(ctx)
	}
}

func recordDroppedMarkers(ctx context.Context, dropped int) {
	if t := currentAnswerTelemetry(ctx); t != nil {
		t.counts.DroppedMarkers = dropped
		t.publish(ctx)
	}
}

func (t *answerTelemetry) recordTool(call obs.AgentToolCall, known, structured bool, outcome any, visible string) {
	if !known {
		t.counts.UnknownTools++
	}
	if call.Refused != "" {
		t.counts.RefusedTools++
		return
	}
	if call.Err != nil {
		t.counts.ToolErrors++
	}
	if call.Tool == "search" {
		t.recordSearch(call.Arguments, outcome, visible, structured)
	}
	// A clipped result can reach the model as an empty placeholder.
	if call.Err != nil || call.Truncated {
		return
	}
	switch result := outcome.(type) {
	case productDetailOut:
		if result.ProductID != "" {
			if t.products == nil {
				t.products = make(map[string]struct{})
			}
			t.products[result.ProductID] = struct{}{}
			t.counts.OpenedProducts = len(t.products)
		}
	case chunkread.Result:
		for _, chunk := range result.Chunks {
			if t.passages == nil {
				t.passages = make(map[string]struct{})
			}
			t.passages[chunk.ID] = struct{}{}
		}
		t.counts.OpenedPassages = len(t.passages)
	}
}

func (t *answerTelemetry) recordSearch(arguments string, outcome any, visible string, structured bool) {
	t.counts.Searches++
	if out, ok := outcome.(searchOut); ok && out.titleLookup {
		switch {
		case out.ProductsError != "":
			t.counts.ProductSearchErrors++
		case out.titleMatches == 0:
			t.counts.ProductSearchesWithoutTitleMatch++
		}
	}
	if t.counts.Searches != 1 {
		return
	}
	var args struct{ Kind string }
	if json.Unmarshal([]byte(arguments), &args) == nil {
		switch args.Kind {
		case "", "auto":
			t.counts.FirstSearch = "mixed"
		case "product", "chunk", "entity":
			t.counts.FirstSearch = args.Kind
		}
	}
	// The transcript can end mid-JSON when the remaining budget is small.
	// Count complete hit objects at the beginning of that transcript.
	dec := json.NewDecoder(strings.NewReader(visible))
	if token, err := dec.Token(); err != nil || token != json.Delim('{') {
		return
	}
	if token, err := dec.Token(); err != nil || token != "hits" {
		return
	}
	if token, err := dec.Token(); err != nil || token != json.Delim('[') {
		return
	}
	for dec.More() {
		var hit struct{ Kind string }
		if err := dec.Decode(&hit); err != nil {
			break
		}
		var opener string
		switch hit.Kind {
		case "product":
			t.counts.ListedProducts++
			opener = "get_product"
		case "chunk":
			t.counts.ListedPassages++
			opener = "get_chunks"
		case "entity":
			t.counts.ListedOther++
			opener = "get_entity"
		default:
			t.counts.ListedOther++
		}
		if opener == "" || structured && !answerToolAllowed(opener) {
			t.counts.ListedUnopenable++
		}
	}
}
