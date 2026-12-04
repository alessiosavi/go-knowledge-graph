package agent

import (
	"cmp"
	"context"
	"fmt"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode"

	"github.com/neo4j/neo4j-go-driver/v6/neo4j"
	"golang.org/x/text/unicode/norm"

	"github.com/alessiosavi/go-knowledge-graph/internal/graph"
	"github.com/alessiosavi/go-knowledge-graph/internal/graph/graphtest"
	"github.com/alessiosavi/go-knowledge-graph/internal/graph/graphtest/namecontract"
)

func TestMatchProductNamesContract(t *testing.T) {
	tag := fmt.Sprintf("name-contract-%d", time.Now().UnixNano())
	domain, other := tag, tag+"-other"
	fixture, tcs := namecontract.Catalogue(tag, domain, other)
	var rows []graph.Product
	for _, row := range fixture {
		rows = append(rows, graph.Product{ID: row.ID, ProductID: row.ProductID, Store: row.Store, Domain: row.Domain, Title: row.Title})
	}
	for _, adapter := range []struct {
		name string
		open func(*testing.T) graphStore
	}{
		{"fake", func(*testing.T) graphStore { return &answerTestStore{matchNames: scanNamedProducts(rows)} }},
		{"graph", func(t *testing.T) graphStore {
			store := graphtest.Store(t)
			seedNamedProductContract(t, tag, rows)
			return store
		}},
	} {
		t.Run(adapter.name, func(t *testing.T) {
			store := adapter.open(t)
			for _, tc := range tcs {
				t.Run(tc.Name, func(t *testing.T) {
					got, err := store.MatchProductNames(t.Context(), tc.Question, domain)
					var actual []namecontract.Match
					for _, name := range got {
						match := namecontract.Match{Span: name.Span, Total: name.Total}
						for _, p := range name.Products {
							match.Products = append(match.Products, namecontract.Row{ID: p.ID, ProductID: p.ProductID, Store: p.Store, Domain: p.Domain, Title: p.Title})
						}
						actual = append(actual, match)
					}
					if err != nil || !reflect.DeepEqual(actual, tc.Want) {
						t.Fatalf("MatchProductNames(%q) = %+v, %v; want %+v", tc.Question, got, err, tc.Want)
					}
				})
			}
		})
	}
}

// scanNamedProducts models the contract on fixture rows by scanning each title.
func scanNamedProducts(products []graph.Product) func(context.Context, string, string) (graph.ProductNameMatches, error) {
	fold := func(s string) string {
		return strings.Map(func(r rune) rune {
			if unicode.IsMark(r) {
				return -1
			}
			return unicode.ToLower(r)
		}, norm.NFKD.String(s))
	}
	words := func(text string) []string {
		return strings.FieldsFunc(fold(text), func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsNumber(r) })
	}
	// The fixture vocabulary uses these stopwords.
	stopwords := []string{"e", "for", "in", "la", "una", "the", "a", "and"}
	sorted := slices.Clone(products)
	slices.SortFunc(sorted, func(a, b graph.Product) int {
		return cmp.Or(cmp.Compare(len(words(a.Title)), len(words(b.Title))), cmp.Compare(fold(a.Title), fold(b.Title)),
			cmp.Compare(a.Store, b.Store), cmp.Compare(a.ProductID, b.ProductID))
	})
	return func(ctx context.Context, text, domain string) (graph.ProductNameMatches, error) {
		var out graph.ProductNameMatches
		for clause := range strings.FieldsFuncSeq(text, func(r rune) bool {
			return strings.ContainsRune(".,;:?!()\n\r\v\f\u0085\u2028\u2029", r)
		}) {
			for tokens := words(clause); len(tokens) >= 2 && len(out) < 4; {
				consumed := 1
				for n := min(5, len(tokens)); n >= 2; n-- {
					if slices.Contains(stopwords, tokens[0]) || slices.Contains(stopwords, tokens[n-1]) {
						continue
					}
					var candidates []graph.Product
					for _, product := range sorted {
						title := words(product.Title)
						if product.Domain == domain && len(title) >= n && slices.Equal(title[:n], tokens[:n]) {
							candidates = append(candidates, product)
						}
					}
					if len(candidates) == 0 {
						continue
					}
					span := strings.Join(tokens[:n], " ")
					if !slices.ContainsFunc(out, func(name graph.ProductNameMatch) bool { return name.Span == span }) {
						out = append(out, graph.ProductNameMatch{Span: span, Total: len(candidates), Products: candidates})
					}
					consumed = n
					break
				}
				tokens = tokens[consumed:]
			}
		}
		return out, ctx.Err()
	}
}

func seedNamedProductContract(t *testing.T, tag string, products []graph.Product) {
	t.Helper()
	driver, err := neo4j.NewDriver(os.Getenv(graphtest.URIEnv), neo4j.NoAuth())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = driver.Close(context.Background()) })
	run := func(query string, params map[string]any) {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		session := driver.NewSession(ctx, neo4j.SessionConfig{})
		defer session.Close(ctx)
		result, err := session.Run(ctx, query, params)
		if err == nil {
			_, err = result.Consume(ctx)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	var rows []map[string]any
	for _, p := range products {
		rows = append(rows, map[string]any{"id": p.ID, "product_id": p.ProductID, "title": p.Title, "store": p.Store, "binding": p.Domain})
	}
	run(`UNWIND $rows AS row
		MERGE (s:ProductStore {store:row.store}) SET s.domain=row.binding, s.name_contract=$tag
		CREATE (:Product {id:row.id, product_id:row.product_id, title:row.title, store:row.store, domain:'stale', name_contract:$tag})`,
		map[string]any{"rows": rows, "tag": tag})
	t.Cleanup(func() {
		run(`MATCH (n) WHERE n.name_contract=$tag DETACH DELETE n`, map[string]any{"tag": tag})
	})
}
