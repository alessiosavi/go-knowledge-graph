package ingest

import (
	"bytes"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/alessiosavi/go-knowledge-graph/internal/config"
)

func TestJSONLDReductionPrioritizesShortMembers(t *testing.T) {
	medium := strings.Repeat("x", 490)
	var members []string
	for i := range 9 {
		members = append(members, fmt.Sprintf(`"attr%d":%q`, i, medium))
	}
	members = append(members, `"price":49.90`, `"price":51.00`, `"eligibleRegion":"IT-ONLY"`)
	loaded := decodeJSONLDPage(t, jsonLDScript(`{"offers":{`+strings.Join(members, ",")+`}}`))
	want := `"offers": {"price":49.90,"price":51.00,"eligibleRegion":"IT-ONLY",` +
		strings.Join(members[:6], ",") + "}"
	if !strings.Contains(loaded.Text, "\n"+want+"\n") {
		t.Errorf("short members and the first six medium members must share the offer line")
	}
	for i := 6; i < 9; i++ {
		if !strings.Contains(loaded.Text, fmt.Sprintf("\n\"offers.attr%d\": %q", i, medium)) {
			t.Errorf("missing continuation for attr%d", i)
		}
	}
}

func TestJSONLDOmitsAndCountsOversizedPropertyKeys(t *testing.T) {
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	allowed := strings.Repeat("界", 85) + "a" // 256 bytes
	oversized := allowed + "b"
	payload := fmt.Sprintf(`{%q:"kept",%q:"omitted", "offers":{%q:49.90,"description":%q}}`,
		allowed, oversized, oversized, strings.Repeat("x", 3600))
	loaded := decodeJSONLDPage(t, jsonLDScript(payload))
	if !strings.Contains(loaded.Text, fmt.Sprintf("\n%q: \"kept\"", allowed)) ||
		strings.Contains(loaded.Text, oversized) || strings.Contains(loaded.Text, "omitted") ||
		strings.Contains(loaded.Text, "49.90") {
		t.Error("overlong keys and their values must be omitted")
	}
	if !strings.Contains(logs.String(), "omitted_keys=2") {
		t.Errorf("expected a warning counting both omitted keys, got %q", logs.String())
	}
}

func FuzzJSONLDChunkBounds(f *testing.F) {
	for _, payload := range []string{
		`[{"name":"Kettle"},{"name":"Toaster"}]`,
		fmt.Sprintf(`{"description":%q,"sku":"AK-1"}`, strings.Repeat("界", 3000)),
		fmt.Sprintf(`{"description":%q}`, strings.Repeat("界 ", 120)+"Complete sentence. "+strings.Repeat("語", 2400)),
		fmt.Sprintf(`{"offers":[{"price":49.90,"description":%q}]}`, strings.Repeat("💡", 1200)),
		`{"offers":{` + strings.Repeat(`"fact":"A short fact",`, 260) + `"price":49.90}}`,
		fmt.Sprintf(`{"offers":{"@type":"Question","acceptedAnswer":%q}}`, strings.Repeat("語", 2100)),
	} {
		f.Add(payload)
	}
	f.Fuzz(func(t *testing.T, payload string) {
		loaded := decodeJSONLDPage(t, jsonLDScript(payload))
		if loaded.StructuredBytes == 0 {
			return
		}
		chunks, err := prepareChunks(config.IngestConfig{ChunkWords: 200}, loaded.Text, loaded.StructuredBytes)
		if err != nil {
			t.Fatal(err)
		}
		tailStart := len(loaded.Text) - loaded.StructuredBytes
		end, count := tailStart, 0
		for _, c := range chunks {
			if c.Start < tailStart {
				continue
			}
			count++
			if c.Start < end || c.End <= c.Start || c.End > len(loaded.Text) ||
				c.Text != loaded.Text[c.Start:c.End] || len(c.Text) > 3900 || !utf8.ValidString(c.Text) {
				t.Fatalf("invalid structured chunk %d: range %d:%d, %d bytes", c.Seq, c.Start, c.End, len(c.Text))
			}
			gap := loaded.Text[end:c.Start]
			if gap != "" && gap != "\n" && gap != "\n\n" {
				t.Fatalf("structured chunk %d skipped rendered bytes at %d:%d", c.Seq, end, c.Start)
			}
			end = c.End
		}
		if count > 500 || (count < 500 && end != len(loaded.Text)) {
			t.Fatalf("%d structured chunks cover bytes %d:%d of %d", count, tailStart, end, len(loaded.Text))
		}
	})
}

func TestJSONLDSectionExactKeysAndSeparators(t *testing.T) {
	product := func(sku string) string {
		return fmt.Sprintf(`{"@type":"Product","sku":%q,"description":%q,"offers":{"price":49.90}}`,
			sku, strings.Repeat("x", 3475))
	}
	for _, payload := range []string{
		"[" + product("AK-1") + "," + product("AK-2") + ` ,{"name":"Other"}]`,
		"[" + product("AK-2") + "," + product("AK-1") + "]",
	} {
		loaded := decodeJSONLDPage(t, jsonLDScript(payload))
		chunks, err := prepareChunks(config.IngestConfig{ChunkWords: 200}, loaded.Text, loaded.StructuredBytes)
		if err != nil {
			t.Fatal(err)
		}
		const offer = `"offers": {"price":49.90}`
		seen := map[string]bool{}
		for _, c := range chunks {
			if !strings.Contains(c.Text, offer) {
				continue
			}
			if c.Text != offer {
				t.Errorf("offer chunk contains bytes outside its property line: %q", c.Text)
			}
			sectionStart := strings.LastIndex(loaded.Text[:c.Start], jsonLDHeading)
			section, _, _ := strings.Cut(loaded.Text[sectionStart:], "\n\n")
			want := "jsonld:" + sha256Hex(strings.TrimSpace(section)+"\x00"+offer)
			if c.ExactKey != want || seen[c.ExactKey] {
				t.Errorf("offer key = %q, want distinct section-based key %q", c.ExactKey, want)
			}
			seen[c.ExactKey] = true
		}
		if len(seen) != 2 {
			t.Errorf("got %d distinct offer chunks, want two", len(seen))
		}
	}
}

func TestJSONLDStructuredChunkCap(t *testing.T) {
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	payload := fmt.Sprintf(`[{"description":%q},{"name":"omitted tail"}]`, strings.TrimSpace(strings.Repeat("Go. ", 5000)))
	loaded := decodeJSONLDPage(t, jsonLDScript(payload))
	chunks, err := prepareChunks(config.IngestConfig{ChunkWords: 1}, loaded.Text, loaded.StructuredBytes)
	if err != nil {
		t.Fatal(err)
	}
	if len(chunks) != 501 || strings.Contains(chunks[len(chunks)-1].Text, "omitted tail") {
		t.Errorf("got %d total chunks, want one visible and 500 structured chunks", len(chunks))
	}
	if !strings.Contains(logs.String(), "omitted_chunks=4501") || strings.Count(logs.String(), "omitted_chunks=") != 1 {
		t.Errorf("expected one warning for 4501 omitted chunks, got %q", logs.String())
	}
}

func TestJSONLDSchemaQuestionTypes(t *testing.T) {
	for _, label := range []string{"Question", "schema:Question", "http://schema.org/Question", "https://schema.org/Question",
		"other:Question", "https://example.test/Question", "question"} {
		for _, array := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/array=%v", label, array), func(t *testing.T) {
				typeValue := fmt.Sprintf("%q", label)
				if array {
					typeValue = `["Thing",` + typeValue + "]"
				}
				answer := strings.Repeat("Full warranty terms apply. ", 65)
				question := fmt.Sprintf(`{"@type":%s,"name":"What is covered?","acceptedAnswer":{"text":%q}}`, typeValue, answer)
				loaded := decodeJSONLDPage(t, jsonLDScript(`{"mainEntity":[`+question+","+question+"]}"))
				got := strings.Contains(loaded.Text, `"mainEntity[0]": `+question)
				want := label == "Question" || label == "schema:Question" ||
					label == "http://schema.org/Question" || label == "https://schema.org/Question"
				if got != want {
					t.Errorf("Question object kept intact = %v, want %v", got, want)
				}
			})
		}
	}
}
