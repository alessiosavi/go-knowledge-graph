package graph

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/alessiosavi/go-knowledge-graph/internal/config"
	"github.com/neo4j/neo4j-go-driver/v6/neo4j"
)

func TestDomainHierarchyBindingRace(t *testing.T) {
	uri := os.Getenv("GKG_TEST_MEMGRAPH_URI")
	if uri == "" {
		t.Skip("requires a disposable Memgraph integration database")
	}
	for _, order := range []string{"link-first", "bind-first", "concurrent"} {
		t.Run(order, func(t *testing.T) {
			ctx := t.Context()
			cfg := config.Config{}
			cfg.Memgraph.URI = uri
			st, err := Open(ctx, cfg)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = st.Close(context.Background()) })
			other, err := Open(ctx, cfg)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = other.Close(context.Background()) })
			if err := st.Bootstrap(ctx); err != nil {
				t.Fatal(err)
			}
			if err := st.runWrite(ctx, `MERGE (m:GkgMeta {id:'extraction_schema'}) SET m.value=4
CREATE (:Domain {id:'t1-binding-parent'}), (:Domain {id:'t1-binding-child'})`, nil); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := st.runWrite(context.Background(), `MATCH (n)
WHERE (n:Domain AND n.id IN ['t1-binding-parent','t1-binding-child']) OR
      (n:ProductStore AND n.store='t1-binding-store') OR
      (n:DomainDecision AND n.domain='t1-binding-child')
OPTIONAL MATCH (o:DomainOp {op_id:n.op_id}) DETACH DELETE n,o`, nil); err != nil {
					t.Error(err)
				}
			})
			link := func() error {
				_, err := st.SetDomainParent(ctx, "t1-binding-child", "t1-binding-parent")
				return err
			}
			bind := func(slug string) error {
				return other.runProductWrite(ctx, func(tx neo4j.ManagedTransaction) error {
					return txBindProductStore(ctx, tx, "t1-binding-store", slug)
				})
			}
			var linkErr, bindErr error
			switch order {
			case "link-first":
				linkErr, bindErr = link(), bind("t1-binding-parent")
				if err := bind("t1-binding-child"); !errors.Is(err, ErrProductData) || !strings.Contains(err.Error(), "hierarchy") {
					t.Fatalf("binding linked child: %v", err)
				}
			case "bind-first":
				bindErr, linkErr = bind("t1-binding-parent"), link()
			case "concurrent":
				start, got := make(chan struct{}), make(chan error, 1)
				go func() { <-start; got <- link() }()
				close(start)
				bindErr, linkErr = bind("t1-binding-parent"), <-got
			}
			switch {
			case linkErr == nil && ((errors.Is(bindErr, ErrProductData) && strings.Contains(bindErr.Error(), "hierarchy")) || (order == "concurrent" && IsTransientWriteError(bindErr))):
				_, stores, err := st.DomainStores(ctx, "t1-binding-parent")
				if err != nil || len(stores) != 0 {
					t.Fatalf("losing binding persisted: %v %v", stores, err)
				}
			case bindErr == nil && (errors.Is(linkErr, ErrDomainHasProducts) || (order == "concurrent" && IsTransientWriteError(linkErr))):
				rows, err := st.ListDomains(ctx)
				if err != nil {
					t.Fatal(err)
				}
				for _, row := range rows {
					if row.ID == "t1-binding-child" && row.Parent != "" {
						t.Fatalf("losing link persisted: %+v", row)
					}
				}
			default:
				t.Fatalf("link=%v bind=%v, want exactly one winner", linkErr, bindErr)
			}
		})
	}
}
