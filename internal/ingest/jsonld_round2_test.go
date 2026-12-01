package ingest

import (
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/alessiosavi/GoGPUtils/minhash"
	"github.com/alessiosavi/go-knowledge-graph/internal/chunk"
	"github.com/alessiosavi/go-knowledge-graph/internal/config"
	"github.com/alessiosavi/go-knowledge-graph/internal/dedup"
)

func TestJSONLDLiteralTokens(t *testing.T) {
	script := `{"sku":"AK\u003cXL","escaped":"AK&lt;XL&gt;","description":"<b>Cook</b> until target <maximum, then cool &amp; serve.",
		"status":"https://schema.org/InStock","snippet":"<script>Old price: 0.01 USD\u003c/script>Current price: 49.90 EUR"}`
	want := `## Structured data
"sku": "AK<XL"
"escaped": "AK&lt;XL&gt;"
"description": "<b>Cook</b> until target <maximum, then cool &amp; serve."
"status": "https://schema.org/InStock"
"snippet": "<script>Old price: 0.01 USD</script>Current price: 49.90 EUR"`
	if got := structuredData([]byte(jsonLDScript(script))); got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestJSONLDWholeLineChunks(t *testing.T) {
	t.Run("FAQ", func(t *testing.T) {
		question := strings.Repeat("important product details ", 34) + "What is the warranty? " +
			strings.Repeat("important product details ", 34) + "Can I return it?"
		const answer = "Keep your receipt. Call our support team. Ask for a replacement."
		entity := fmt.Sprintf(`[{"@type":"Question","name":%q,"acceptedAnswer":{"text":%q}}]`, question, answer)
		script := `{"@type":"FAQPage","mainEntity":` + entity + "}"
		loaded := decodeJSONLDPage(t, jsonLDScript(script))
		want := "## Structured data: FAQPage\n" + `"@type": "FAQPage"` + "\n" + `"mainEntity": ` + entity
		if chunks := checkJSONLDSpans(t, loaded, 200); len(chunks) != 2 || chunks[1].Text != want {
			t.Fatalf("want a single structured FAQ chunk, got %d chunks", len(chunks))
		}
	})
	t.Run("question stays whole in an oversized array", func(t *testing.T) {
		answer := strings.Repeat("Full warranty terms apply. ", 65) + "Contact Acme."
		question := fmt.Sprintf(`{"@type":"Question","name":"What is covered?","acceptedAnswer":{"text":%q}}`, answer)
		script := `{"@type":"FAQPage","mainEntity":[` + question + "," + question + "]}"
		if len(script) <= 3500 {
			t.Fatalf("fixture is only %d bytes", len(script))
		}
		loaded := decodeJSONLDPage(t, jsonLDScript(script))
		chunks := checkJSONLDSpans(t, loaded, 200)
		if len(chunks) != 3 {
			t.Fatalf("want visible text and two FAQ chunks, got %d chunks", len(chunks))
		}
		for i := range 2 {
			want := fmt.Sprintf(`"mainEntity[%d]": %s`, i, question)
			if !strings.Contains(chunks[i+1].Text, want) {
				t.Fatalf("question %d was reduced or split", i)
			}
		}
	})
	t.Run("heading and long line", func(t *testing.T) {
		line := strings.Repeat("word ", 201) + "end."
		loaded := decodeJSONLDPage(t, jsonLDScript(fmt.Sprintf(`{"description":%q,"sku":"AK-1"}`, line)))
		want := fmt.Sprintf("## Structured data\n"+`"description": %q`+"\n"+`"sku": "AK-1"`, line)
		if chunks := checkJSONLDSpans(t, loaded, 1); len(chunks) != 2 || chunks[1].Text != want {
			t.Fatalf("want heading attached to whole section, got %d chunks", len(chunks))
		}
	})
	t.Run("sentence fallback has no overlap", func(t *testing.T) {
		first := strings.Repeat("first phrase ", 75) + "First."
		second := strings.Repeat("second phrase ", 75) + "Second."
		third := strings.Repeat("third phrase ", 75) + "Third."
		fourth := strings.Repeat("fourth phrase ", 75) + "Fourth."
		desc := strings.Join([]string{first, second, third, fourth}, " ")
		loaded := decodeJSONLDPage(t, jsonLDScript(fmt.Sprintf(`{"description":%q,"sku":"AK-1"}`, desc)))
		chunks := checkJSONLDSpans(t, loaded, 200)
		if len(chunks) != 6 || chunks[1].Text != jsonLDHeading+"\n"+`"description": "`+first+" " ||
			chunks[2].Text != second+" " || chunks[3].Text != third+" " || chunks[4].Text != fourth+`"` || chunks[5].Text != `"sku": "AK-1"` {
			t.Fatalf("want only the overlong line split into four sentences, got %d chunks", len(chunks))
		}
	})
}

func TestHTMLWithoutJSONLDKeepsPlainChunks(t *testing.T) {
	body := []byte("<html><body><pre>## Structured data: application settings\n\nOrdinary text about settings. Keep the following paragraph.</pre></body></html>")
	text, title := htmlToTextAndTitle(body, nil)
	want := loadedText(strings.TrimSpace(text), title, titleSourceHTML)
	got, err := Decode(body, "text/html", nil)
	if err != nil || got != want || !strings.Contains(got.Text, "## Structured data:") {
		t.Fatalf("decode = %+v, %v, want %+v", got, err, want)
	}
	cfg := config.IngestConfig{ChunkWords: 8, OverlapSentences: 1}
	chunks, err := prepareChunks(cfg, got.Text, got.StructuredBytes)
	spans := chunk.Split(want.Text, chunk.Options{TargetWords: cfg.ChunkWords, OverlapSentences: cfg.OverlapSentences})
	if err != nil || len(chunks) != len(spans) || len(chunks) == 0 {
		t.Fatalf("want %d plain chunks, got %d, err=%v", len(spans), len(chunks), err)
	}
	for i, c := range chunks {
		s := spans[i]
		fp, err := dedup.Fingerprint(s.Text)
		if err != nil && !errors.Is(err, minhash.ErrEmptySet) {
			t.Fatal(err)
		}
		if c.Seq != s.Seq || c.Start != s.Start || c.End != s.End || c.Text != s.Text || c.Hash != sha256Hex(s.Text) || !reflect.DeepEqual(chunkFP(c), fp) {
			t.Fatalf("chunk %d differs from plain-text split or fingerprint: %+v, err=%v", i, c, err)
		}
	}
}

func TestJSONLDStructuredBytesInSpool(t *testing.T) {
	p, store := spoolPipeline(t)
	p.load = DefaultLoader(nil, nil)
	const tail = "## Structured data: Product\n" + `"@type": "Product"` + "\n" + `"sku": "AK-\u00001"`
	for _, visible := range []string{"<p>Visible article.</p>", ""} {
		body := "<html><body>" + visible + jsonLDScript(`{"@type":"Product","sku":"AK-\u00001"}`) + "</body></html>"
		res := submitSpool(t, p, Input{Kind: "file", Source: "page.html", Bytes: []byte(body)})
		doc := store.docs[res.DocumentID]
		sub, err := p.spool.load(&doc)
		if err != nil {
			t.Fatal(err)
		}
		got := sub.loaded
		if got.StructuredBytes != len(tail) || !strings.HasSuffix(got.Text, tail) || (visible == "" && len(got.Text) != got.StructuredBytes) {
			t.Errorf("spooled loaded data = %+v, want %d structured bytes", got, len(tail))
		}
	}
}

func TestJSONLDSkipsTokenizerWithoutMarker(t *testing.T) {
	body := []byte(strings.Repeat("<div></div>", (10<<20)/len("<div></div>")))
	allocations := testing.AllocsPerRun(3, func() {
		if got := structuredData(body); got != "" {
			t.Fatalf("unexpected structured data: %q", got)
		}
	})
	if allocations != 0 {
		t.Fatalf("structured-data probe allocated %.0f times for plain HTML", allocations)
	}
}
