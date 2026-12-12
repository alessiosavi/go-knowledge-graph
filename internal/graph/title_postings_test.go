package graph

import (
	"fmt"
	"reflect"
	"testing"
)

func testTitleCatalog(t testing.TB, n int) *ProductLinkIndex {
	idx := &ProductLinkIndex{}
	budget := productLinkBudget{maxRows: n}
	for i := range n {
		idx.addProductSearchRow(Product{ID: fmt.Sprint(i), ProductID: fmt.Sprint(i), Domain: fmt.Sprint(i % 2), Title: fmt.Sprintf("Model %d kit kit", i), Brand: "Café"}, &budget)
	}
	return idx
}
func TestPostingsParity(t *testing.T) {
	idx := testTitleCatalog(t, 100)
	posts := titlePostings(t.Context(), idx.searchRows, 16<<20)
	if len(posts["kit"]) != 100 || titlePostings(t.Context(), idx.searchRows, 5) != nil {
		t.Fatal("duplicate postings or missing budget cap")
	}
	for _, q := range []string{"Kit", "kit kit", "Model 29 Kit Kit", "Café 29", "30 31", "absent", "29 29"} {
		for _, d := range []string{"", "0", "1"} {
			words := ProductSearchTokens(FoldProductSearchText(q))
			idx.postings = nil
			want, err := idx.searchProducts(t.Context(), words, d, 20)
			if err != nil {
				t.Fatal(err)
			}
			idx.postings = posts
			got, err := idx.searchProducts(t.Context(), words, d, 20)
			if err != nil || !reflect.DeepEqual(got, want) {
				t.Fatalf("query %s domain %s got %v err %v want %v", q, d, got, err, want)
			}
		}
	}
}
func BenchmarkTitleCandidates(b *testing.B) {
	for _, n := range []int{1327, 13270} {
		idx := testTitleCatalog(b, n)
		words := []string{"cafe", "123"}
		for _, mode := range []string{"scan", "postings"} {
			if mode == "postings" {
				idx.postings = titlePostings(b.Context(), idx.searchRows, 16<<20)
			}
			b.Run(fmt.Sprintf("%d/%s", n, mode), func(b *testing.B) {
				for b.Loop() {
					rows, err := idx.searchProducts(b.Context(), words, "", 3)
					if err != nil || len(rows) != 1 {
						b.Fatal(rows, err)
					}
				}
			})
		}
	}
}
