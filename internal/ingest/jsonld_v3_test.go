package ingest

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/alessiosavi/go-knowledge-graph/internal/config"
	"github.com/alessiosavi/go-knowledge-graph/internal/graph"
	"github.com/alessiosavi/go-knowledge-graph/internal/textclean"
)

func TestJSONLDExactJSONValues(t *testing.T) {
	script := `{"@id":"#item","sku":"AK<XL>","sku":"Model <XL> 2026","gtin":"00123",
		"price":49.90,"quotedPrice":"49.90","large":1e9999,"url":"?a=1&not=2",
		"literal":"Citt\u00e0\u2028a\u2029b\u0000c","mpn":"Series &not=2 A",
		"batch":"https://id.gs1.org/01/09506000134352/10/BATCH........07"}`
	loaded := decodeJSONLDPage(t, jsonLDScript(script))
	want := "## Structured data\n" + `"@id": "#item"
"sku": "AK<XL>"
"sku": "Model <XL> 2026"
"gtin": "00123"
"price": 49.90
"quotedPrice": "49.90"
"large": 1e9999
"url": "?a=1&not=2"
"literal": "Città` + "\u2028a\u2029b" + `\u0000c"
"mpn": "Series &not=2 A"
"batch": "https://id.gs1.org/01/09506000134352/10/BATCH........07"`
	if loaded.StructuredBytes != len(want) || loaded.Text != "Visible article.\n\n"+want {
		t.Fatalf("tail length %d, text %q, want %d bytes and tail %q", loaded.StructuredBytes, loaded.Text, len(want), want)
	}
}

func TestJSONLDEscapesHiddenCharacters(t *testing.T) {
	const original = "Acme \u202e exe\u0085.txt"
	script := "{\"@type\":\"Pro\u202educt\",\"name\":\"" + original + "\",\"escaped\":\"\\u2066x\"}"
	want := "## Structured data: Pro duct\n\"@type\": \"Pro\\u202educt\"\n\"name\": \"Acme \\u202e exe\\u0085.txt\"\n\"escaped\": \"\\u2066x\""
	loaded := decodeJSONLDPage(t, jsonLDScript(script))
	tail := loaded.Text[len(loaded.Text)-loaded.StructuredBytes:]
	if tail != want {
		t.Fatalf("tail = %q, want %q", tail, want)
	}
	if cleaned, stats := textclean.Clean(loaded.Text); cleaned != loaded.Text {
		t.Errorf("the decoded text still needs cleaning: %+v", stats)
	}
	// The escapes mean the same value.
	var name string
	line := strings.Split(tail, "\n")[2]
	if err := json.Unmarshal([]byte(strings.TrimPrefix(line, "\"name\": ")), &name); err != nil || name != original {
		t.Errorf("escaped value = %q, %v, want %q", name, err, original)
	}
}

func TestJSONLDGraphMembersRenderOnce(t *testing.T) {
	const want = "## Structured data: Product\n\"@type\": \"Product\"\n\"name\": \"Kettle\""
	for _, tc := range []struct{ name, script, want string }{
		{"context and graph only", `{"@context":"https://schema.org","@graph":[{"@type":"Product","name":"Kettle"}]}`, want},
		{"wrapper with its own member", `{"@context":"https://schema.org","name":"Page","@graph":[{"@type":"Product","name":"Kettle"}]}`, "## Structured data\n\"name\": \"Page\"\n\n" + want},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := structuredData([]byte(jsonLDScript(tc.script))); got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestJSONLDOfferQualifiersStayTogether(t *testing.T) {
	long := strings.TrimSpace(strings.Repeat("ordinary fixture detail. ", 200))
	const facts = `"price":49.90,"priceCurrency":"EUR","priceValidUntil":"2026-12-01"`
	for _, tc := range []struct{ name, script, line string }{
		{"short offer", fmt.Sprintf(`{"@type":"Product","description":%q,"offers":{%s}}`, long, facts), `"offers": {` + facts + "}"},
		{"long offer", fmt.Sprintf(`{"offers":{"price":49.90,"description":%q,"priceCurrency":"EUR","priceValidUntil":"2026-12-01"}}`, long), `"offers": {` + facts + "}"},
		{"long offer array", fmt.Sprintf(`{"offers":[{"price":49.90,"description":%q,"priceCurrency":"EUR","priceValidUntil":"2026-12-01"},{"price":1e9999}]}`, long), `"offers[0]": {` + facts + "}"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			loaded := decodeJSONLDPage(t, jsonLDScript(tc.script))
			if tc.line != "" && !strings.Contains(loaded.Text, "\n"+tc.line) {
				t.Fatalf("price, currency and validity must share one property line, wanted %q", tc.line)
			}
			for _, target := range []int{1, 200} {
				chunks := checkJSONLDSpans(t, loaded, target)
				found := false
				for _, c := range chunks {
					if !strings.Contains(c.Text, "49.90") {
						continue
					}
					found = true
					if !strings.Contains(c.Text, "EUR") || !strings.Contains(c.Text, "2026-12-01") {
						t.Errorf("target %d split the qualifiers from the price: %.150q", target, c.Text)
					}
				}
				if !found {
					t.Errorf("target %d lost the price", target)
				}
			}
		})
	}
}

func TestJSONLDHebrewBoundary(t *testing.T) {
	const visible = "<p>Open the חנות online today.</p>"
	body := []byte("<html><body>" + visible + jsonLDScript(`{"@type":"Product","name":"Acme א","description":"Catalog א","brand":"Brand א","sku":"AK 1"}`) + "</body></html>")
	loaded, err := Decode(body, "text/html", nil)
	if err != nil {
		t.Fatal(err)
	}
	start := len(loaded.Text) - loaded.StructuredBytes
	if start != len("Open the חנות online today.\n\n") || !strings.HasSuffix(loaded.Text, `"sku": "AK 1"`) {
		t.Fatalf("wrong tail boundary %d in %q", start, loaded.Text)
	}
	section := loaded.Text[start:]
	if chunks := checkJSONLDSpans(t, loaded, 1); len(chunks) != 2 || chunks[1].ExactKey != "jsonld:"+sha256Hex(section+"\x00"+section) {
		t.Fatalf("wrong tail chunks: %+v", chunks)
	}
}

func checkJSONLDSpans(t *testing.T, loaded Loaded, target int) []graph.Chunk {
	t.Helper()
	chunks, err := prepareChunks(config.IngestConfig{ChunkWords: target, OverlapSentences: 1}, loaded.Text, loaded.StructuredBytes)
	if err != nil {
		t.Fatal(err)
	}
	start := len(loaded.Text) - loaded.StructuredBytes
	end := start
	for i, c := range chunks {
		if c.Seq != i || c.Text != loaded.Text[c.Start:c.End] {
			t.Fatalf("wrong sequence or offsets for chunk %d", i)
		}
		if c.Start >= start {
			if c.Start < end || strings.TrimSpace(loaded.Text[end:c.Start]) != "" ||
				!strings.HasPrefix(c.ExactKey, "jsonld:") || len(c.MinhashSig) != 0 {
				t.Fatalf("invalid structured chunk %d at byte %d, want %d", i, c.Start, end)
			}
			end = c.End
		}
	}
	if end != len(loaded.Text) {
		t.Fatalf("chunks stopped at byte %d, want %d", end, len(loaded.Text))
	}
	return chunks
}

func TestJSONLDSpoolRejectsInvalidBoundary(t *testing.T) {
	p, store := spoolPipeline(t)
	p.load = DefaultLoader(nil, nil)
	body := []byte("<html><body><p>Visible article.</p>" + jsonLDScript(`{"@type":"Offer","price":49.90}`) + "</body></html>")
	res := submitSpool(t, p, Input{Kind: "file", Source: "offer.html", Bytes: body})
	doc := store.docs[res.DocumentID]
	path := spoolPath(p, res.DocumentID)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	sub, err := p.spool.load(&doc)
	if err != nil || sub.loaded.StructuredBytes == 0 {
		t.Fatalf("valid spool: %v, structured bytes %d", err, sub.loaded.StructuredBytes)
	}
	original := sub.loaded
	for _, n := range []int{-1, len("ice: 49.90"), len(original.Text) + 1} {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			bad := strings.Replace(string(data), fmt.Sprintf(`"StructuredBytes":%d`, original.StructuredBytes), fmt.Sprintf(`"StructuredBytes":%d`, n), 1)
			if bad == string(data) {
				t.Fatal("spool fixture missing metadata")
			}
			if err := os.WriteFile(path, []byte(bad), 0600); err != nil {
				t.Fatal(err)
			}
			got, err := p.spool.load(&doc)
			if err != nil || got.loaded.StructuredBytes != 0 || got.loaded.Text != original.Text {
				t.Fatalf("invalid spool boundary %d should preserve text and clear metadata: %+v, %v", n, got.loaded, err)
			}
		})
	}
}

func TestJSONLDTitleUsesVisibleTextOnly(t *testing.T) {
	loaded := decodeJSONLDPage(t, jsonLDScript(`{"@type":"Product\n# Injected\u0000\u2028Thing","name":"Hidden title"}`))
	doc, err := prepareSubmission(Input{Kind: "file", Source: "index.html"}, &loaded)
	if err != nil {
		t.Fatal(err)
	}
	if doc.Title != "" || !strings.Contains(loaded.Text, "## Structured data: Product # Injected Thing\n") {
		t.Fatalf("unexpected title %q and rendered text %q", doc.Title, loaded.Text)
	}
}
