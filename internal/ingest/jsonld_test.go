package ingest

import (
	"fmt"
	"os"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/alessiosavi/go-knowledge-graph/internal/config"
)

func TestDecodeJSONLDAcmeProduct(t *testing.T) {
	body, err := os.ReadFile("testdata/acme-product.html")
	if err != nil {
		t.Fatal(err)
	}
	load := DefaultLoader(nil, nil)
	loaded, err := load(t.Context(), Input{Kind: "file", Source: "product.html", Bytes: body})
	if err != nil {
		t.Fatal(err)
	}
	chunks, err := prepareChunks(config.IngestConfig{}, loaded.Text, loaded.StructuredBytes)
	if err != nil {
		t.Fatal(err)
	}
	if len(chunks) != 3 {
		t.Fatalf("want article, product and FAQ chunks, got %q", loaded.Text)
	}
	for _, want := range []string{"AK-1", "0012345678905", "49.90", "InStock"} {
		if !strings.Contains(chunks[1].Text, want) {
			t.Errorf("product chunk missing %q: %q", want, chunks[1].Text)
		}
	}
	found := false
	for line := range strings.SplitSeq(chunks[2].Text, "\n") {
		if strings.Contains(line, "Is it dishwasher safe?") && strings.Contains(line, "No.") {
			found = true
		}
	}
	if !found {
		t.Errorf("want the question and answer on the same line: %q", chunks[2].Text)
	}
}

func TestDecodeJSONLDOrderAndFormatting(t *testing.T) {
	scripts := `<script type=" APPLICATION/LD+JSON ; charset=utf-8"> ` + "\uFEFF" + ` <!--
	{"@graph":[
		{"@context":{"name":"private context"},"@id":"#item","@type":["https://schema.org/Product","Thing"],
		 "name":"<b>Acme</b> &amp; kettle","image":"private image","brand":{"@id":"#brand"},
		 "offers":[{"price":49.90,"@type":"Offer"},{"price":1.2e+3}],
		 "tags":["first",true,"002"],"breaks":"one\n\t two"},
		{"@id":"#missing"},{"@id":"#shop"}
	]}
	--></script>
	<script type="application/javascript">{"name":"unrelated script"}</script>
	<script type="application/ld+json"><![CDATA[
		[{"@id":"#brand","headline":"Acme brand"},{"@type":"Thing","name":"Other"}]
	]]></script>
	<script type="application/ld+json">{"@type":"Thing","name":"Other"}</script>`
	want := `Visible article.

## Structured data: https://schema.org/Product, Thing
"@id": "#item"
"@type": ["https://schema.org/Product","Thing"]
"name": "<b>Acme</b> &amp; kettle"
"brand": {"@id":"#brand"}
"offers": [{"price":49.90,"@type":"Offer"},{"price":1.2e+3}]
"tags": ["first",true,"002"]
"breaks": "one\n\t two"

## Structured data
"@id": "#missing"

## Structured data
"@id": "#shop"

## Structured data
"@id": "#brand"
"headline": "Acme brand"

## Structured data: Thing
"@type": "Thing"
"name": "Other"`
	if got := decodeJSONLDPage(t, scripts).Text; got != want {
		t.Errorf("decoded text:\n%s\nwant:\n%s", got, want)
	}
}

func TestDecodeJSONLDIsDeterministic(t *testing.T) {
	for _, keys := range []int{1, 60, 200} {
		t.Run(fmt.Sprint(keys), func(t *testing.T) {
			var fields, lines []string
			for i := keys - 1; i >= 0; i-- {
				fields = append(fields, fmt.Sprintf(`"key%d": %d`, i, i))
				lines = append(lines, fmt.Sprintf(`"key%d": %d`, i, i))
			}
			scripts := jsonLDScript("{" + strings.Join(fields, ",") + "}")
			first := decodeJSONLDPage(t, scripts)
			second := decodeJSONLDPage(t, scripts)
			if first.Text != second.Text || first.Hash != second.Hash {
				t.Fatal("re-decoding changed the text or hash")
			}
			if !strings.HasSuffix(first.Text, strings.Join(lines, "\n")) {
				t.Fatal("fields departed from source order")
			}
		})
	}
}

func TestDecodeJSONLDHostileInput(t *testing.T) {
	const survivor = `{"name":"surviving block"}`
	for _, tc := range []struct {
		name, scripts, want, excluded string
	}{
		{"deep", jsonLDScript(strings.Repeat("[", 10000)+`{"name":"too deep"}`+strings.Repeat("]", 10000)) + jsonLDScript(survivor), "surviving block", "too deep"},
		{"large", jsonLDScript(`{"name":"oversized`+strings.Repeat("a", 1<<20)+`"}`) + jsonLDScript(survivor), "surviving block", "oversized"},
		{"many", jsonLDScript(survivor) + strings.Repeat(jsonLDScript(`{"name":"repeat"}`), 999) + jsonLDScript(`{"name":"too late"}`), "surviving block", "too late"},
		{"invalid JSON", jsonLDScript(`{"name":"trailing garbage"} {}`) + jsonLDScript(survivor), "surviving block", "trailing garbage"},
		{"invalid UTF-8", jsonLDScript("{\"name\":\"invalid bytes \xff\"}") + jsonLDScript(survivor), "surviving block", "invalid bytes"},
		{"unterminated", jsonLDScript(survivor) + `<script type="application/ld+json">{"name":"no end tag"}`, "surviving block", "no end tag"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			text := decodeJSONLDPage(t, tc.scripts).Text
			if !strings.HasPrefix(text, "Visible article.") || !strings.Contains(text, tc.want) || strings.Contains(text, tc.excluded) || !utf8.ValidString(text) {
				t.Errorf("unexpected decoded text (length %d): %.200q", len(text), text)
			}
		})
	}
}

func TestDecodeJSONLDOutputLimits(t *testing.T) {
	t.Run("block bytes", func(t *testing.T) {
		scripts := jsonLDScript(`{"name":"first","padding":"` + strings.Repeat("x", 256<<10-100) + `"}`)
		scripts += jsonLDScript(`{"name":"second","padding":"` + strings.Repeat("x", 256<<10-100) + `"}`)
		scripts += jsonLDScript(`{"name":"over budget","padding":"` + strings.Repeat("x", 200) + `"}`)
		got := decodeJSONLDPage(t, scripts).Text
		if !strings.Contains(got, "second") || strings.Contains(got, "over budget") {
			t.Fatal("total block byte budget was not applied")
		}
	})
	t.Run("oversized line leaves later facts", func(t *testing.T) {
		description := strings.Repeat("prose ", 22000)
		payload := fmt.Sprintf(`[{"offers":{"description":%q},"gtin":"0012345678905"},{"@type":"Offer","price":49.90,"priceCurrency":"EUR"}]`, description)
		got := structuredData([]byte(jsonLDScript(payload)))
		if strings.Contains(got, "prose") || !strings.Contains(got, `"gtin": "0012345678905"`) || !strings.Contains(got, `"price": 49.90`) {
			t.Fatalf("oversized line hid independent facts: %.200q", got)
		}
	})
	t.Run("line count", func(t *testing.T) {
		var values strings.Builder
		for i := range 510 {
			fmt.Fprintf(&values, `{"name":"item%d"},`, i)
		}
		got := structuredData([]byte(jsonLDScript(`{"items":[` + values.String() + `{"name":"last"}]}`)))
		if lines := strings.Count(got, "\n") + 1; lines != 500 || !strings.HasSuffix(got, `"items[498]": {"name":"item498"}`) {
			t.Errorf("want 499 item lines and one heading, got %d lines", lines)
		}
	})
	t.Run("byte cap exact fit", func(t *testing.T) {
		const capacity = 128 << 10
		prefix := jsonLDHeading + "\n" + `"padding": "`
		payload := fmt.Sprintf(`[{"padding":%q},{"name":"second"}]`, strings.Repeat("x", capacity-len(prefix)-1))
		got := structuredData([]byte(jsonLDScript(payload)))
		if len(got) != capacity || !strings.HasSuffix(got, `x"`) {
			t.Fatalf("want one complete property line ending at byte %d, got %d", capacity, len(got))
		}
	})
}

func TestDecodeJSONLDChunkBoundaries(t *testing.T) {
	name := strings.Repeat("界", 80)
	scripts := jsonLDScript(fmt.Sprintf(`[{"@type":"Organization","name":%q},
		{"@type":["LongOrganizationTypeName","%s","LongThirdType","LongFourthType","LongFifthType"],"name":"Other"}]`,
		name, strings.Repeat("界", 12)))
	loaded := decodeJSONLDPage(t, scripts)
	chunks := checkJSONLDSpans(t, loaded, 1)
	if len(chunks) != 3 {
		t.Fatalf("want article and two structured data chunks, got %q", loaded.Text)
	}
	if chunks[0].Text != "Visible article." || !strings.HasPrefix(chunks[1].Text, "## Structured data: Organization\n"+`"@type": "Organization"`+"\n"+`"name": "`+name) ||
		!strings.HasPrefix(chunks[2].Text, "## Structured data: LongOrganizationTypeName, ") {
		t.Fatalf("unexpected chunks: %+v", chunks)
	}
	heading, _, _ := strings.Cut(chunks[2].Text, "\n")
	if len(heading) > 60 || !utf8.ValidString(heading) {
		t.Errorf("invalid heading (%d bytes): %q", len(heading), heading)
	}
}

func TestDecodeJSONLDWithoutVisibleContent(t *testing.T) {
	body := "<html><head>" + jsonLDScript(`{"@type":"Thing","name":"Data only"}`) + "</head><body></body></html>"
	got, err := Decode([]byte(body), "text/html", nil)
	if err != nil || got.Text != "## Structured data: Thing\n"+`"@type": "Thing"`+"\n"+`"name": "Data only"` {
		t.Fatalf("decode = %q, %v", got.Text, err)
	}
	if got.StructuredBytes != len(got.Text) {
		t.Fatalf("JSON-LD-only tail length = %d, want %d", got.StructuredBytes, len(got.Text))
	}

	body = `<html><head><script>window.foo = "ignored";</script></head><body></body></html>`
	if _, err := Decode([]byte(body), "text/html", nil); err == nil || err.Error() != "ingest: decode html: no text content" {
		t.Fatalf("empty page error = %v", err)
	}
}

func decodeJSONLDPage(t *testing.T, scripts string) Loaded {
	t.Helper()
	body := "<html><body><p>Visible article.</p>" + scripts + "</body></html>"
	got, err := Decode([]byte(body), "text/html", nil)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func jsonLDScript(json string) string {
	return `<script type="application/ld+json">` + json + "</script>"
}
