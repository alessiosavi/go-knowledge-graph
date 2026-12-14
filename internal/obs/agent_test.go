package obs

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/alessiosavi/go-knowledge-graph/internal/config"
)

func TestAgentAskLogRedactsSummaryURLs(t *testing.T) {
	previous := slog.Default()
	t.Cleanup(func() { slog.SetDefault(previous) })
	var output bytes.Buffer
	slog.SetDefault(LogTo(&output))
	var cfg config.Config
	cfg.Agent.Log = config.AgentLogCalls
	ctx, ask := StartAgentAsk(t.Context(), cfg, AgentRouteAsk)
	ask.Question("Read https://fixture.invalid/?key=question-token&sku=42", "catalog")
	ask.Projection([]string{"shop.example:https://fixture.invalid/item", "fixture.invalid:part@2", "fixture.invalid:item"},
		[]string{"shop.example:https://fixture.invalid/item?api_key=alternative-token", "fixture.invalid:part?2"}, 0,
		[]string{"See <https://fixture.invalid/?access_token=warning-token>.",
			"[See https://[2001:db8::1]/?KEY=ipv6-token]—100% free."})
	ask.Finish(ctx, nil)

	var line struct {
		Question     string   `json:"question"`
		Cards        []string `json:"cards"`
		Alternatives []string `json:"alternatives"`
		Warnings     []string `json:"warnings"`
	}
	if err := json.Unmarshal(output.Bytes(), &line); err != nil {
		t.Fatal(err)
	}
	if line.Question != "Read https://fixture.invalid/?key=REDACTED&sku=42" {
		t.Errorf("question = %q", line.Question)
	}
	if !slices.Equal(line.Cards, []string{"[redacted-id]", "[redacted-id]", "fixture.invalid:item"}) {
		t.Errorf("cards = %v", line.Cards)
	}
	if !slices.Equal(line.Alternatives, []string{"[redacted-id]", "[redacted-id]"}) {
		t.Errorf("alternatives = %v", line.Alternatives)
	}
	if !slices.Equal(line.Warnings, []string{"See <https://fixture.invalid/?access_token=REDACTED>.",
		"[See https://[2001:db8::1]/?KEY=REDACTED]—100% free."}) {
		t.Errorf("warnings = %v", line.Warnings)
	}
}

func TestAgentAskLogProductIDAllowlist(t *testing.T) {
	previous := slog.Default()
	t.Cleanup(func() { slog.SetDefault(previous) })
	var output bytes.Buffer
	slog.SetDefault(LogTo(&output))
	var cfg config.Config
	cfg.Agent.Log = config.AgentLogCalls

	const redacted = "[redacted-id]"
	graphID := "0123456789abcdef0123456789abcdef"
	maxID := "a1.b-store.example:" + strings.Repeat("A0._-", 25) + "a0_"
	ids := []string{
		graphID, "9.test:1", maxID,
		strings.ToUpper(graphID), graphID[1:], graphID + "f", "bare-sku",
		"Shop.example:1", "shop:1", "shop.x:1", ".shop.example:1", "shop.example:",
		"shop.example:bad/id", "shop.example:bad%2Fid", "shop.example:bad:id", "shop.example:é",
		"shop.example:1\n", maxID + "x", "shop.example:data:text/plain,fixture-payload",
	}
	want := []string{graphID, "9.test:1", maxID}
	for range ids[len(want):] {
		want = append(want, redacted)
	}
	ctx, ask := StartAgentAsk(t.Context(), cfg, AgentRouteAsk)
	ask.ContextProducts(ids)
	ask.Projection(ids, ids, 0, nil)
	ask.Finish(ctx, nil)

	var line map[string]json.RawMessage
	if err := json.Unmarshal(output.Bytes(), &line); err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{"context_product_ids", "cards", "alternatives"} {
		var got []string
		if err := json.Unmarshal(line[field], &got); err != nil {
			t.Fatalf("decode %s: %v", field, err)
		}
		if !slices.Equal(got, want) {
			t.Errorf("%s = %v, want %v", field, got, want)
		}
	}
}

type agentLogSize struct{ lines, appBytes, dockerBytes int }

func (s *agentLogSize) Write(line []byte) (int, error) {
	record, err := json.Marshal(struct {
		Log    string `json:"log"`
		Stream string `json:"stream"`
		Time   string `json:"time"`
	}{string(line), "stderr", "2026-12-10T12:34:56.123456789Z"})
	if err != nil {
		return 0, err
	}
	s.lines++
	s.appBytes += len(line)
	s.dockerBytes += len(record) + 1
	return len(line), nil
}

func TestAgentAskLogFixtureSizes(t *testing.T) {
	previous := slog.Default()
	t.Cleanup(func() { slog.SetDefault(previous) })
	for _, profile := range []struct {
		name        string
		turns       int
		calls       int
		resultBytes int
	}{
		{"representative", 2, 5, 2 << 10},
		{"large", 30, 16, 32 << 10},
	} {
		const prefix = `{"chunks":[{"id":"lamp-product-page","text":"`
		const suffix = `"}]}`
		const text = "This floor lamp has a brushed steel base, an adjustable warm LED head, and a foot switch. "
		bodyBytes := profile.resultBytes - len(prefix) - len(suffix)
		result := []byte(prefix + strings.Repeat(text, bodyBytes/len(text)+1)[:bodyBytes] + suffix)
		for _, mode := range []string{config.AgentLogCalls, config.AgentLogFull} {
			t.Run(profile.name+"/"+mode, func(t *testing.T) {
				var size agentLogSize
				slog.SetDefault(LogTo(&size))
				var cfg config.Config
				cfg.Agent.Log, cfg.Agent.Model, cfg.Agent.APIKey = mode, "fixture-model", "fixture-credential"
				ctx, ask := StartAgentAsk(t.Context(), cfg, AgentRouteAsk)
				ask.Question("Which adjustable floor lamp has a brushed steel base and a warm light for reading?", "fixture.example")
				for range profile.turns {
					step := ask.NextStep(30)
					for i := 1; i <= profile.calls; i++ {
						ask.ToolCall(ctx, AgentToolCall{
							Step: step, Call: i, Tool: "search",
							Arguments: `{"query":"brushed steel adjustable floor lamp","kind":"product","limit":5}`,
							Duration:  125 * time.Millisecond, Result: result, ResultBytes: len(result),
						})
					}
				}
				ask.Answer("The brushed steel floor lamp fits: it has an adjustable warm LED head and a foot switch.", "answered")
				ask.Finish(ctx, nil)
				if size.lines != profile.turns*profile.calls+1 || size.dockerBytes <= size.appBytes {
					t.Fatalf("unexpected fixture log counts: %+v", size)
				}
				t.Logf("%d log lines, %d app bytes/ask, %d modeled json-file bytes/ask", size.lines, size.appBytes, size.dockerBytes)
			})
		}
	}
}
