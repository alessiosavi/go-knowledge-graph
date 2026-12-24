package evalgate

import (
	"strings"
	"testing"
)

func TestEvalGateGoldRecordOnlyCitationMigration(t *testing.T) {
	const entry = `{"row_id":"q","absolute":true,"expect":"cards","alternatives":"any","cite_groups":`
	const chunk = "0123456789abcdef0123456789abcdef-c1"
	mixed := `[["record:p1","` + chunk + `"]]`
	if _, err := LoadGold(strings.NewReader(entry + mixed + "}")); err != nil {
		t.Fatalf("mixed group with a chunk ID: %v", err)
	}
	groups := `[["` + chunk + `"],["record:p1","record:p2"]]`
	if _, err := LoadGold(strings.NewReader(entry + groups + "}")); err == nil || !strings.Contains(err.Error(), "Spec C") {
		t.Fatalf("record-only citation group needs a migration error, got %v", err)
	}
}

func TestEvalGateGoldDistinctEligibleAndReturnedCitations(t *testing.T) {
	const chunk = "0123456789abcdef0123456789abcdef-c1"
	const goldJSON = `{"row_id":"q","absolute":true,"expect":"cards","alternatives":"any","min_distinct_eligible":3,"eligible_product_ids":["p1","p2","p3"],"cite_groups":[["` + chunk + `"]]}`
	gold, err := LoadGold(strings.NewReader(goldJSON))
	if err != nil {
		t.Fatal(err)
	}
	row := Row{PreCleaningReply: "Sample [[" + chunk + "]].", Response: Response{
		Products:     []Card{{ProductID: "p1"}, {ProductID: "p1"}, {ProductID: "other"}},
		Alternatives: []Card{{ProductID: "p2"}, {ProductID: "p3"}},
		Passages:     []Passage{{ChunkID: chunk}},
	}}
	if GoldPass(row, gold["q"]) {
		t.Fatal("one qualifying card passed a threshold of three")
	}
	row.Response.Products = append(row.Response.Products, Card{ProductID: "p2"}, Card{ProductID: "p3"})
	if !GoldPass(row, gold["q"]) {
		t.Fatal("three distinct eligible cards with the returned citation failed")
	}
	row.VisibleEvidence = []byte(`[{"tool":"get_chunks","visible":"{\"chunks\":[{\"id\":\"` + chunk + `\"}]}"}]`)
	row.Response.Passages = nil
	if GoldPass(row, gold["q"]) {
		t.Fatal("raw-reply marker for an unreturned passage earned credit")
	}
}
