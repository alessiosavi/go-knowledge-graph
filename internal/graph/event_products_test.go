package graph

import (
	"testing"

	"github.com/alessiosavi/go-knowledge-graph/internal/eventdate"
)

func TestEventProductsMemgraph(t *testing.T) {
	st := scopedReadTestStore(t)
	foldTestWrite(t, st, `
CREATE (a:Product:ScopedReadFixture {id:'event-fixture-a', store:'shop.example', category:'  Fixture COURSES ', title:'Course fixture'}),
       (b:Product:ScopedReadFixture {id:'event-fixture-b', store:'shop.example', category:'Golf course accessories', title:'Accessory fixture'}),
       (c:Product:ScopedReadFixture {id:'event-fixture-c', store:'shop.example', category:'Training', subcategory:$subcategory, title:'Event fixture'}),
       (a)-[:HAS_TEXT {key:'z_dates'}]->(:ProductText:ScopedReadFixture {store:'shop.example', text:'17 April 2026'}),
       (a)-[:HAS_TEXT {key:'variant', variant_position:0}]->(:ProductText:ScopedReadFixture {store:'shop.example', text:'2027-01-01'}),
       (a)-[:HAS_TEXT {key:'cross_store'}]->(:ProductText:ScopedReadFixture {store:'other.example', text:'2027-01-01'}),
       (b)-[:HAS_TEXT {key:'expiry'}]->(:ProductText:ScopedReadFixture {store:'shop.example', text:'2027-01-01'}),
       (c)-[:HAS_TEXT {key:'description'}]->(:ProductText:ScopedReadFixture {store:'shop.example', text:'No year here'})
WITH a UNWIND range(1,8) AS i
CREATE (a)-[:HAS_TEXT {key:'spec'+toString(i)}]->(:ProductText:ScopedReadFixture {store:'shop.example', text:'Effective in 2026'})`,
		map[string]any{"subcategory": "Fixture\tWebinar"})
	got, err := st.EventProducts(t.Context(), []string{"event-fixture-a", "event-fixture-b", "event-fixture-c", "event-fixture-a", "missing"})
	if err != nil {
		t.Fatal(err)
	}
	first, second := got["event-fixture-a"], got["event-fixture-c"]
	if len(got) != 2 || first.Title != "Course fixture" || second.Title != "Event fixture" || len(second.Texts) != 0 {
		t.Fatalf("event records = %+v", got)
	}
	if len(first.Texts) != 9 || first.Texts[8] != (eventdate.Text{Key: "z_dates", Text: "17 April 2026"}) {
		t.Fatalf("record texts = %+v", first.Texts)
	}
}
