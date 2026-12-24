package agent

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/alessiosavi/go-knowledge-graph/internal/config"
	"github.com/alessiosavi/go-knowledge-graph/internal/conversation"
	"github.com/alessiosavi/go-knowledge-graph/internal/graph"
)

func checkMarks(t *testing.T, text string, seen *seenIndex, products, chunks []string, dropped int, summary string) {
	t.Helper()
	got := resolveAnswerMarks(text, seen, config.MaxAnswerProducts)
	if !slices.Equal(got.Products, products) || !slices.Equal(got.Chunks, chunks) || got.NotReturned != dropped {
		t.Fatalf("marks = %+v, want products %v, chunks %v, not returned %d", got, products, chunks, dropped)
	}
	if cleaned := cleanSummary(text, got.Spans); cleaned != summary {
		t.Errorf("summary = %q, want %q", cleaned, summary)
	}
}

func TestResolveMarksPrefixNotCitation(t *testing.T) {
	seen := newSeenIndex()
	seen.addProduct("00000000000000000000000000000001", "shop.example:1")
	checkMarks(t, "[[shop.example:12]]", seen, nil, nil, 1, "")
	checkMarks(t, "[[shop.example:12 is unavailable", seen, nil, nil, 0, "[[shop.example:12 is unavailable")
}

func TestResolveMarksUnterminatedKeepsProse(t *testing.T) {
	seen := newSeenIndex()
	seen.addProduct("00000000000000000000000000000001", "shop.example:1")
	checkMarks(t, "Pick it [[shop.example:1. Next sentence.", seen, []string{"shop.example:1"}, nil, 0, "Pick it. Next sentence.")
}

func TestResolveMarksLongestSeenWins(t *testing.T) {
	seen := newSeenIndex()
	seen.addProduct("00000000000000000000000000000001", "shop.example:1")
	seen.addProduct("00000000000000000000000000000002", "shop.example:1.")
	checkMarks(t, "Pick it [[shop.example:1. Next sentence.", seen, []string{"shop.example:1."}, nil, 0, "Pick it Next sentence.")
}

func TestAnswerReview1RejectsLongestPrefixWithInvalidBoundary(t *testing.T) {
	seen := newSeenIndex()
	seen.addProduct("00000000000000000000000000000001", "shop.example:1")
	seen.addProduct("00000000000000000000000000000002", "shop.example:1.foo")
	checkMarks(t, "Select [[shop.example:1.foobar", seen, nil, nil, 0, "Select [[shop.example:1.foobar")
}

func TestResolveMarksSeparatorIDsNotCandidates(t *testing.T) {
	seen := newSeenIndex()
	seen.addProduct("00000000000000000000000000000001", "shop.example:1")
	seen.addProduct("00000000000000000000000000000002", "shop.example:1],")
	for _, text := range []string{"Pick [[shop.example:1], .", "Pick [[shop.example:1],]]."} {
		checkMarks(t, text, seen, []string{"shop.example:1"}, nil, 0, "Pick.")
	}
}

func TestResolveMarksTrailingPunctuation(t *testing.T) {
	seen := newSeenIndex()
	seen.addProduct("00000000000000000000000000000001", "shop.example:1")
	for _, punct := range []string{".", ";", ":", "!", "?", ")"} {
		t.Run(punct, func(t *testing.T) {
			checkMarks(t, "Pick [[shop.example:1"+punct, seen, []string{"shop.example:1"}, nil, 0, "Pick"+punct)
		})
	}
}

func TestAnswerReview2_1UnterminatedPunctuationRequiresBoundary(t *testing.T) {
	seen := newSeenIndex()
	seen.addProduct("00000000000000000000000000000001", "shop.example:1")
	for _, punct := range []string{".", ";", ":", "!", "?", ")"} {
		t.Run(punct, func(t *testing.T) {
			checkMarks(t, "[[shop.example:1"+punct+"variant", seen, nil, nil, 0, "[[shop.example:1"+punct+"variant")
			checkMarks(t, "Pick [[shop.example:1"+punct+"\u00a0Next.", seen, []string{"shop.example:1"}, nil, 0, "Pick"+punct+"\u00a0Next.")
		})
	}
}

func TestAnswerReviewBotUnterminatedBeforeNextGroup(t *testing.T) {
	seen := newSeenIndex()
	seen.addProduct("00000000000000000000000000000001", "shop.example:1")
	seen.addProduct("00000000000000000000000000000002", "shop.example:2")
	// A malformed group closes only at its own "]]", never at a later group's.
	checkMarks(t, "A [[shop.example:1] is lighter than B [[shop.example:2]].", seen,
		[]string{"shop.example:1", "shop.example:2"}, nil, 0, "A is lighter than B.")
}

func TestResolveMarksUnterminatedBeforeNextRole(t *testing.T) {
	seen := newSeenIndex()
	seen.addProduct("00000000000000000000000000000001", "shop.example:1")
	seen.addProduct("00000000000000000000000000000002", "shop.example:2")
	const prefix = "Compare "
	for _, tc := range []struct {
		name, firstMark, secondMark string
		products, alternatives      []string
	}{
		{"alternative then match", "[[!alt: 00000000000000000000000000000001 ", "[[00000000000000000000000000000002]]", []string{"shop.example:2"}, []string{"shop.example:1"}},
		{"match then alternative", "[[00000000000000000000000000000001 ", "[[!alt: 00000000000000000000000000000002]]", []string{"shop.example:1"}, []string{"shop.example:2"}},
		{"same product promoted to match", "[[!alt: 00000000000000000000000000000001, ", "[[shop.example:1]]", []string{"shop.example:1"}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			text := prefix + tc.firstMark + tc.secondMark + "."
			marks := resolveAnswerMarks(text, seen, config.MaxAnswerProducts)
			if !slices.Equal(marks.Products, tc.products) || !slices.Equal(marks.Alternatives, tc.alternatives) || marks.NotReturned != 0 {
				t.Errorf("marks = %+v, want products %v and alternatives %v with no dropped tokens", marks, tc.products, tc.alternatives)
			}
			boundary := len(prefix) + len(tc.firstMark)
			wantSpans := [][2]int{{len(prefix), boundary}, {boundary, len(text) - 1}}
			if !slices.Equal(marks.Spans, wantSpans) {
				t.Errorf("spans = %v, want %v", marks.Spans, wantSpans)
			}
			if got := cleanSummary(text, marks.Spans); got != "Compare." {
				t.Errorf("summary = %q, want %q", got, "Compare.")
			}
		})
	}
}

func TestResolveMarksTabIDByGraphID(t *testing.T) {
	seen := newSeenIndex()
	seen.addProduct("00000000000000000000000000000001", "shop.example:1\t2")
	checkMarks(t, "Pick [[00000000000000000000000000000001]].", seen, []string{"shop.example:1\t2"}, nil, 0, "Pick.")
	checkMarks(t, "Pick [[shop.example:1\t2]].", seen, nil, nil, 0, "Pick [[shop.example:1\t2]].")
}

func TestResolveMarksSpansMatchCleaning(t *testing.T) {
	text := "A [[shop.example:a]].\nB [[shop.example:b], .\nC"
	seen := newSeenIndex()
	seen.addProduct("a", "shop.example:a")
	seen.addProduct("b", "shop.example:b")
	marks := resolveAnswerMarks(text, seen, config.MaxAnswerProducts)
	if want := [][2]int{{2, 20}, {24, 43}}; !slices.Equal(marks.Spans, want) {
		t.Fatalf("spans = %v, want %v", marks.Spans, want)
	}
	if got := cleanSummary(text, marks.Spans); got != "A.\nB.\nC" {
		t.Errorf("summary = %q", got)
	}
}

func TestAnswerReview3CitationGroupsStopAtLineBreaks(t *testing.T) {
	seen := newSeenIndex()
	seen.addProduct("00000000000000000000000000000001", "shop.example:1")
	seen.addProduct("00000000000000000000000000000002", "shop.example:2")
	for _, tc := range []struct{ name, newline string }{
		{"LF", "\n"}, {"CRLF", "\r\n"}, {"CR", "\r"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			text := "One [[shop.example:1." + tc.newline + "Two [[shop.example:2]]."
			checkMarks(t, text, seen, []string{"shop.example:1", "shop.example:2"}, nil, 0, "One."+tc.newline+"Two.")
		})
	}
}

func TestParseMarksForms(t *testing.T) {
	seen := newSeenIndex()
	seen.addProduct("a", "shop.example:a")
	seen.addProduct("b", "shop.example:b")
	seen.addProduct("0000000000000000000000000000000c", "shop.example:comma,id")
	seen.addProduct("0000000000000000000000000000000d", "shop.example:space id")
	seen.addExcerpt(responseChunkA, Excerpt{Tool: "search", Text: "Text"})
	for _, tc := range []struct {
		mark     string
		products []string
		chunks   []string
		dropped  int
	}{
		{"[[shop.example:a]]", []string{"shop.example:a"}, nil, 0},
		{"[[shop.example:a, shop.example:b]]", []string{"shop.example:a", "shop.example:b"}, nil, 0},
		{"[[shop.example:a], [shop.example:b]]", []string{"shop.example:a", "shop.example:b"}, nil, 0},
		{"[[shop.example:a], ", []string{"shop.example:a"}, nil, 0},
		{"[[shop.example:b, shop.example:b, shop.example:a, " + responseChunkA + "]]", []string{"shop.example:b", "shop.example:a"}, []string{responseChunkA}, 0},
		{"[[shop.example:document, shop.example:unseen, shop.example:context]]", nil, nil, 3},
		{"[[0000000000000000000000000000000c, 0000000000000000000000000000000d]]", []string{"shop.example:comma,id", "shop.example:space id"}, nil, 0},
	} {
		t.Run(tc.mark, func(t *testing.T) {
			checkMarks(t, "Pick "+tc.mark+".", seen, tc.products, tc.chunks, tc.dropped, "Pick.")
		})
	}
}

func TestCleanSummary(t *testing.T) {
	const hash = "0123456789abcdef0123456789ABCDEF"
	for _, tc := range []struct{ text, want string }{
		{"Rapporto 1:2.", "Rapporto 1:2."},
		{"**Lumina** [[shop.example:x]].", "**Lumina**."},
		{"Cite " + hash + "-c12.", "Cite."},
		{"**Keep**\n| a | b |\n| x" + hash + " | y |", "**Keep**\n| a | b |\n| x" + hash + " | y |"},
		{"A !", "A !"},
		{"  [[shop.example:x]]", "  "},
	} {
		t.Run(tc.text, func(t *testing.T) {
			marks := resolveAnswerMarks(tc.text, newSeenIndex(), config.MaxAnswerProducts)
			if got := cleanSummary(tc.text, marks.Spans); got != tc.want {
				t.Errorf("summary = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestAnswerReview5SummaryPreservesLeadingIndentation(t *testing.T) {
	for _, tc := range []struct{ name, text, summary string }{
		{"indented block", "Example:\n\n    [[shop.example:unknown]].", "Example:\n\n    ."},
		{"first line", "    [[shop.example:unknown]].", "    ."},
		{"after CR", "Example:\r\t  [[shop.example:unknown]].", "Example:\r\t  ."},
		{"after CRLF", "Example:\r\n    [[shop.example:unknown]].", "Example:\r\n    ."},
		{"after text", "    Example [[shop.example:unknown]] .", "    Example."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			checkMarks(t, tc.text, nil, nil, nil, 1, tc.summary)
		})
	}
}

func TestAnswerReview2_2SummaryKeepsOnlyOriginalIndentation(t *testing.T) {
	for _, tc := range []struct{ name, text, summary string }{
		{"spaces", "  [[shop.example:unknown]]  .", "  ."},
		{"tab", "\t[[shop.example:unknown]]  .", "\t."},
		{"mixed after CRLF", "Example:\r\n\t  [[shop.example:unknown]]  !", "Example:\r\n\t  !"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			checkMarks(t, tc.text, nil, nil, nil, 1, tc.summary)
		})
	}
}

func TestParseMarksRuledOutProductGetsNoCard(t *testing.T) {
	seen := newSeenIndex()
	seen.addProduct("a", "shop.example:a")
	seen.addProduct("b", "shop.example:b")
	checkMarks(t, "Pick A [[shop.example:a]], skip B.", seen, []string{"shop.example:a"}, nil, 0, "Pick A, skip B.")
}

func TestResponseMarksGrammar(t *testing.T) {
	const graphID = "0123456789abcdef0123456789abcdef"
	const chunkID = "fedcba9876543210fedcba9876543210-c2"
	seen := newSeenIndex()
	seen.addProduct(graphID, "shop.example:a")
	seen.addProduct("arbitrary", "shop.example:b")
	seen.addExcerpt(chunkID, Excerpt{Tool: "search", Text: "Passage"})
	input := "Keep [[arbitrary]], [[other text]] and [[unclosed. Pick A[[" + graphID + "]]. Cite [[" + chunkID + "]]. Skip [[shop.example:unseen]]."
	marks := resolveAnswerMarks(input, seen, config.MaxAnswerProducts)
	if !slices.Equal(marks.Products, []string{"shop.example:a"}) ||
		!slices.Equal(marks.Chunks, []string{chunkID}) || marks.NotReturned != 1 {
		t.Errorf("marks = %+v, want one product, one chunk and one unseen marker", marks)
	}
	const want = "Keep, other text and unclosed. Pick A. Cite. Skip."
	if got := marks.summary(input); got != want {
		t.Errorf("summary = %q, want %q", got, want)
	}
}

func TestResponseMarksRecoverPrefixedIDs(t *testing.T) {
	const graphA = "0123456789abcdef0123456789abcdef"
	const graphB = "fedcba9876543210fedcba9876543210"
	const bareVariant = "dddddddddddddddddddddddddddddddd"
	const fullVariant = "shop.example:variant"
	const productB = "other.example:sku:blue"
	const chunk = "chunk:manual:1"
	const unknown = "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee"
	seen := newSeenIndex()
	seen.record("get_product", productDetailOut{ProductDetail: graph.ProductDetail{
		Product:  graph.Product{ID: graphA, ProductID: lampA, Store: "shop.example"},
		Variants: []graph.ProductVariant{{ProductID: bareVariant}, {ProductID: fullVariant}},
	}})
	seen.addProduct(graphB, productB)
	seen.products["1031"] = lampA // Legacy lookup can contain a replay alias.
	seen.products["shop.example:member"] = lampA
	seen.addExcerpt(responseChunkA, Excerpt{Tool: "get_chunks"})
	seen.addExcerpt(chunk, Excerpt{Tool: "get_chunks"})
	seen.addProduct("", "earliest:"+productB)
	seen.addProduct("", "other.example:"+graphA)

	for _, tc := range []struct {
		name, text, summary            string
		products, alternatives, chunks []string
		dropped                        int
	}{
		{name: "store then graph ID", text: "Pick [[shop.example:" + graphA + "]].", summary: "Pick.", products: []string{lampA}},
		{name: "unknown example store then product ID", text: "Pick [[placeholder.example:" + productB + "]].", summary: "Pick.", products: []string{productB}},
		{name: "own store then product ID", text: "Pick [[other.example:" + productB + "]].", summary: "Pick.", products: []string{productB}},
		{name: "passage label", text: "Read [[chunk id: " + responseChunkA + "]].", summary: "Read.", chunks: []string{responseChunkA}},
		{name: "several prefixes and spaces", text: "Pick [[\tproduct id : candidate:  shop.example :\u2009" + graphA + " ]].", summary: "Pick.", products: []string{lampA}},
		{name: "wrong store", text: "Pick [[shop.example:" + graphB + "]].", summary: "Pick.", dropped: 1},
		{name: "wrong store before empty segment", text: "Pick [[shop.example::" + graphB + "]].", summary: "Pick.", dropped: 1},
		{name: "wrong store before label", text: "Pick [[shop.example:label:" + graphB + "]].", summary: "Pick.", dropped: 1},
		{name: "wrong store before matching store", text: "Pick [[shop.example:other.example:" + graphB + "]].", summary: "Pick.", dropped: 1},
		{name: "wrong store after label", text: "Pick [[label:shop.example:" + graphB + "]].", summary: "Pick.", dropped: 1},
		{name: "wrong store before product ID", text: "Pick [[shop.example:" + productB + "]].", summary: "Pick.", dropped: 1},
		{name: "exact ID before wrong store check", text: "Pick [[other.example:" + graphA + "]].", summary: "Pick.", products: []string{"other.example:" + graphA}},
		{name: "exact ID before suffix", text: "Pick [[earliest:" + productB + "]].", summary: "Pick.", products: []string{"earliest:" + productB}},
		{name: "first full suffix wins", text: "Pick [[item:earliest:" + productB + "]].", summary: "Pick.", products: []string{"earliest:" + productB}},
		{name: "bare source", text: "Pick [[item:1031]].", summary: "Pick.", dropped: 1},
		{name: "bare variant with graph ID shape", text: "Pick [[item:" + bareVariant + "]].", summary: "Pick.", dropped: 1},
		{name: "exact variant still resolves", text: "Pick [[" + bareVariant + "]].", summary: "Pick.", products: []string{lampA}},
		{name: "full variant", text: "Pick [[item:" + fullVariant + "]].", summary: "Pick.", dropped: 1},
		{name: "full replay alias", text: "Pick [[item:shop.example:member]].", summary: "Pick.", dropped: 1},
		{name: "unknown compact", text: "Pick [[shop.example:" + unknown + "]].", summary: "Pick.", dropped: 1},
		{name: "unknown spaced", text: "Pick [[product id: other.example:missing]].", summary: "Pick."},
		{name: "case-sensitive", text: "Pick [[item:" + strings.ToUpper(graphA) + "]].", summary: "Pick.", dropped: 1},
		{name: "whole suffix required", text: "Pick [[item:" + graphA + "-more]].", summary: "Pick.", dropped: 1},
		{name: "punctuation in chunk ID", text: "Read [[evidence:" + chunk + "]].", summary: "Read.", chunks: []string{chunk}},
		{name: "group compact and exact", text: "Pick [[shop.example:" + graphA + ", " + productB + "]].", summary: "Pick.", products: []string{lampA, productB}},
		{name: "group spaced and exact", text: "Pick [[product id: " + lampA + ", " + productB + "]].", summary: "Pick.", products: []string{lampA, productB}},
		{name: "partly known group", text: "Pick [[" + lampA + ", " + unknown + ", " + chunk + "]].", summary: "Pick.", products: []string{lampA}, chunks: []string{chunk}, dropped: 1},
		{name: "partly known group with recovery", text: "Pick [[product id: " + lampA + ", " + unknown + ", " + chunk + "]].", summary: "Pick.", products: []string{lampA}, chunks: []string{chunk}, dropped: 1},
		{name: "group with prose", text: "Pick [[product id: " + lampA + ", keep this text]].", summary: "Pick keep this text."},
		{name: "legacy spaces separate tokens", text: "Pick [[" + lampA + " " + productB + "]].", summary: "Pick.", products: []string{lampA, productB}},
		{name: "code span with bracketed prose", text: "Keep `[[chunk id: unknown]]`.", summary: "Keep `[[chunk id: unknown]]`."},
		{name: "unterminated marker", text: "Keep [[item:" + lampA + " on the same line.", summary: "Keep on the same line."},
		{name: "deduplication and alternative promotion", text: "Try [[!alt: product id: " + lampA + ", " + productB + "]]. Pick [[shop.example:" + graphA + ", " + lampA + "]].", summary: "Try. Pick.", products: []string{lampA}, alternatives: []string{productB}},
		{name: "JSON value only", text: `{"[[shop.example:` + graphA + `]]":"Pick [[shop.example:` + graphA + `]].","number":[[12345678901234567890123456789012]]}`, summary: `{"[[shop.example:` + graphA + `]]":"Pick .","number":[[12345678901234567890123456789012]]}`, products: []string{lampA}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			marks := resolveAnswerMarks(tc.text, seen, config.MaxAnswerProducts)
			if !slices.Equal(marks.Products, tc.products) || !slices.Equal(marks.Alternatives, tc.alternatives) ||
				!slices.Equal(marks.Chunks, tc.chunks) || marks.NotReturned != tc.dropped {
				t.Errorf("marks = %+v, want products %v, alternatives %v, chunks %v, dropped %d",
					marks, tc.products, tc.alternatives, tc.chunks, tc.dropped)
			}
			if got := marks.summary(tc.text); got != tc.summary {
				t.Errorf("summary = %q, want %q", got, tc.summary)
			}
		})
	}
}

func TestResponseMarksDoNotRecoverHiddenVariant(t *testing.T) {
	const hidden = "shop.example:hidden-variant"
	out := productDetailOut{
		ProductDetailWithMentions: graph.ProductDetailWithMentions{
			ProductDetail: graph.ProductDetail{Product: graph.Product{ProductID: lampA, Store: "shop.example"}},
		},
		selectedVariant: hidden,
	}
	wire, err := json.Marshal(out)
	if err != nil || strings.Contains(string(wire), hidden) {
		t.Fatalf("tool payload includes the hidden variant or failed to marshal: %s (%v)", wire, err)
	}
	seen := newSeenIndex()
	seen.record("get_product", out)
	exact := resolveAnswerMarks("[["+hidden+"]]", seen, 1)
	if !slices.Equal(exact.Products, []string{lampA}) || exact.NotReturned != 0 {
		t.Errorf("exact variant = %+v, want the canonical product", exact)
	}
	prefixed := resolveAnswerMarks("[[item:"+hidden+"]]", seen, 1)
	if len(prefixed.Products) != 0 || prefixed.NotReturned != 1 {
		t.Errorf("prefixed variant = %+v, want one drop", prefixed)
	}
}

func TestResponseMarksRecoveryLimits(t *testing.T) {
	seen := newSeenIndex()
	seen.addProduct("", lampA)
	const label = "item:"
	const padding = 512 - len(label) - len(lampA) - 1
	atByteLimit := label + strings.Repeat("é", padding/2) + strings.Repeat("x", padding%2) + ":" + lampA
	longExactID := "shop.example:" + strings.Repeat("x", 512)
	seen.addProduct("", longExactID)
	for _, tc := range []struct {
		name, id, product string
		dropped           int
	}{
		{name: "512 bytes", id: atByteLimit, product: lampA},
		{name: "513 bytes", id: "x" + atByteLimit, dropped: 1},
		{name: "four cuts", id: label + strings.Repeat(":", 3) + lampA, product: lampA},
		{name: "five cuts", id: label + strings.Repeat(":", 4) + lampA, dropped: 1},
		{name: "colon-heavy", id: label + strings.Repeat(":", 4096) + lampA},
		{name: "long exact ID", id: longExactID, product: longExactID},
	} {
		t.Run(tc.name, func(t *testing.T) {
			marks := resolveAnswerMarks("[["+tc.id+"]]", seen, 1)
			var want []string
			if tc.product != "" {
				want = []string{tc.product}
			}
			if !slices.Equal(marks.Products, want) || marks.NotReturned != tc.dropped {
				t.Errorf("marks = %+v, want products %v and %d drops", marks, want, tc.dropped)
			}
		})
	}
}

func TestResponseMarksRecoveredProductsUseProductCap(t *testing.T) {
	seen := newSeenIndex()
	seen.addProduct("", lampA)
	seen.addProduct("", lampB)
	seen.addExcerpt(responseChunkA, Excerpt{Tool: "get_chunks"})
	text := "Pick [[label:" + lampA + ", " + lampB + "]]. Read [[chunk id: " + responseChunkA + "]]."
	marks := resolveAnswerMarks(text, seen, 1)
	if !slices.Equal(marks.Products, []string{lampA}) || !slices.Equal(marks.Chunks, []string{responseChunkA}) ||
		marks.NotReturned != 0 || marks.summary(text) != "Pick. Read." {
		t.Fatalf("marks = %+v and summary = %q, want first product and passage with no drops", marks, marks.summary(text))
	}
}

func TestResponseMarksRecoveryUsesRetainedEvidence(t *testing.T) {
	const graphA = "0123456789abcdef0123456789abcdef"
	const graphB = "fedcba9876543210fedcba9876543210"
	seen := newSeenIndex()
	seen.addProduct(graphA, lampA)
	seen.addProduct(graphB, "other.example:blue")
	retainCompactionEvidence(seen, &conversation.Checkpoint{
		Evidence: conversation.Evidence{Products: []conversation.ProductRef{{ID: lampA}}},
	})
	text := "Pick [[other.example:" + graphA + "]]. Ignore [[label:" + graphB + "]]."
	marks := resolveAnswerMarks(text, seen, config.MaxAnswerProducts)
	if !slices.Equal(marks.Products, []string{lampA}) || marks.NotReturned != 1 || marks.summary(text) != "Pick. Ignore." {
		t.Fatalf("marks = %+v, want the retained product and one drop", marks)
	}
}

func TestResolveAlternativeMarks(t *testing.T) {
	seen := newSeenIndex()
	seen.addProduct("00000000000000000000000000000001", "shop.example:1")
	seen.addProduct("00000000000000000000000000000002", "alt:shop.example:1")
	seen.addExcerpt(responseChunkA, Excerpt{Tool: "search", Text: "Passage"})
	for _, tc := range []struct {
		name, text, summary            string
		products, alternatives, chunks []string
		dropped                        int
	}{
		{"closed", "Try [[!alt: shop.example:1]].", "Try.", nil, []string{"shop.example:1"}, nil, 0},
		{"unterminated", "Try [[!alt: shop.example:1. More prose.", "Try. More prose.", nil, []string{"shop.example:1"}, nil, 0},
		{"unterminated unknown stays in prose", "[[!alt: unknown", "[[!alt: unknown", nil, nil, nil, 0},
		{"glued", "Try [[!alt:shop.example:1]].", "Try.", nil, []string{"shop.example:1"}, nil, 0},
		{"uppercase and leading whitespace", "Try [[\t !ALT: 00000000000000000000000000000001]].", "Try.", nil, []string{"shop.example:1"}, nil, 0},
		{"mixed with unknown tokens", "Try [[!alt: shop.example:1, " + responseChunkA + ", shop.example:unknown, shop.example:absent]].", "Try.", nil, []string{"shop.example:1"}, []string{responseChunkA}, 2},
		{"prefix only", "[[!alt:]]", "[[!alt:]]", nil, nil, nil, 0},
		{"plain alt store", "Pick [[alt:shop.example:1]].", "Pick.", []string{"alt:shop.example:1"}, nil, nil, 0},
		{"literal prose", "The literal !alt: stays.", "The literal !alt: stays.", nil, nil, nil, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			marks := resolveAnswerMarks(tc.text, seen, config.MaxAnswerProducts)
			if !slices.Equal(marks.Products, tc.products) || !slices.Equal(marks.Alternatives, tc.alternatives) ||
				!slices.Equal(marks.Chunks, tc.chunks) || marks.NotReturned != tc.dropped {
				t.Errorf("marks = %+v, want products %v, alternatives %v, chunks %v, not returned %d",
					marks, tc.products, tc.alternatives, tc.chunks, tc.dropped)
			}
			if got := cleanSummary(tc.text, marks.Spans); got != tc.summary {
				t.Errorf("summary = %q, want %q", got, tc.summary)
			}
		})
	}
}

func TestResolvePastMarks(t *testing.T) {
	const past = "[[!past: " + lampA + "]]"
	const match = "[[" + lampA + "]]"
	const alternative = "[[!alt: " + lampA + "]]"
	const current = "[[" + lampB + "]]"
	const graphA = "00000000000000000000000000000001"
	seen := newSeenIndex()
	seen.addProduct(graphA, lampA)
	seen.addProduct("", lampB)
	for _, tc := range []struct {
		name, text, summary string
		products            []string
		dropped             int
	}{
		{"past alone", "Over " + past + ".", "Over.", nil, 0},
		{"past then match", "Over " + past + match + ".", "Over.", nil, 0},
		{"match then past", "Over " + match + past + ".", "Over.", nil, 0},
		{"past then alternative", "Over " + past + alternative + ".", "Over.", nil, 0},
		{"alternative then past", "Over " + alternative + past + ".", "Over.", nil, 0},
		{"limit", "Over " + match + past + ". Ahead " + current + ".", "Over. Ahead.", []string{lampB}, 0},
		{"JSON", `{"answer":"Over ` + past + `."}`, `{"answer":"Over ."}`, nil, 0},
		{"unterminated", "Over [[!past: " + lampA + ". More prose.", "Over. More prose.", nil, 0},
		{"glued", "Over [[!past:" + lampA + "]].", "Over.", nil, 0},
		{"uppercase and leading whitespace", "Over [[\t !PAST: " + graphA + "]].", "Over.", nil, 0},
		{"spaced label and graph alias", "Over [[!past: product id: " + graphA + "]]" + match + ".", "Over.", nil, 0},
		{"unknown ID", "Over [[!past: shop.example:missing]].", "Over.", nil, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			marks := resolveAnswerMarks(tc.text, seen, 1)
			if !slices.Equal(marks.Products, tc.products) || len(marks.Alternatives) != 0 || marks.NotReturned != tc.dropped {
				t.Errorf("marks = %+v, want products %v, no alternatives and %d unresolved", marks, tc.products, tc.dropped)
			}
			if got := marks.summary(tc.text); got != tc.summary {
				t.Errorf("summary = %q, want %q", got, tc.summary)
			}
		})
	}
}

func TestResolveMatchTakesPrecedence(t *testing.T) {
	seen := newSeenIndex()
	seen.addProduct("00000000000000000000000000000001", "shop.example:1")
	seen.addProduct("00000000000000000000000000000002", "shop.example:2")
	for _, text := range []string{
		"[[!alt: 00000000000000000000000000000001, 00000000000000000000000000000002]] [[shop.example:1]]",
		"[[shop.example:1]] [[!alt: 00000000000000000000000000000001, 00000000000000000000000000000002]]",
	} {
		t.Run(text, func(t *testing.T) {
			marks := resolveAnswerMarks(text, seen, config.MaxAnswerProducts)
			if !slices.Equal(marks.Products, []string{"shop.example:1"}) ||
				!slices.Equal(marks.Alternatives, []string{"shop.example:2"}) || marks.NotReturned != 0 {
				t.Fatalf("marks = %+v", marks)
			}
		})
	}
}

func TestResolveMarksProductLimitKeepsChunkLimit(t *testing.T) {
	seen := newSeenIndex()
	for _, id := range []string{"a", "b", "c"} {
		seen.addProduct(id, "shop.example:"+id)
	}
	var text strings.Builder
	text.WriteString("[[!alt: shop.example:a, shop.example:b, shop.example:c]] [[shop.example:b]]")
	for i := 1; i <= 11; i++ {
		id := fmt.Sprintf("%032x-c0", i)
		seen.addExcerpt(id, Excerpt{Tool: "search", Text: "Passage"})
		fmt.Fprintf(&text, " [[%s]]", id)
	}
	marks := resolveAnswerMarks(text.String(), seen, 2)
	if !slices.Equal(marks.Products, []string{"shop.example:b"}) ||
		!slices.Equal(marks.Alternatives, []string{"shop.example:a"}) ||
		len(marks.Chunks) != 10 || marks.Chunks[9] != fmt.Sprintf("%032x-c0", 10) || marks.NotReturned != 0 {
		t.Fatalf("unexpected marks: %+v", marks)
	}
}
