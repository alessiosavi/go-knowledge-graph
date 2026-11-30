package graph

import (
	"testing"

	"github.com/alessiosavi/go-knowledge-graph/internal/domain"
)

func TestExactScope(t *testing.T) {
	all, err := (*Store)(nil).ResolveScope(t.Context(), "")
	if err != nil || !all.All() || all.Root != "" || all.Domains != nil || !all.Contains("any") || !all.Contains("") {
		t.Fatalf("all scope = %+v, %v", all, err)
	}
	s := Exact("child")
	if s.Root != "child" || s.All() || !s.Contains("child") || s.Contains("parent") || s.Contains("") {
		t.Fatalf("exact scope = %+v", s)
	}
}

func TestScopedTextQueryKeepsExactQuery(t *testing.T) {
	const call = "CALL text_search.search('chunk_text_v2', $q) YIELD node, score WITH node, score WHERE "
	const text = ` AND (data.text:"word" data.text:"second")`
	child := `data.domain_tok:"` + domain.DomainToken("child") + `"`
	parent := `data.domain_tok:"` + domain.DomainToken("parent") + `"`
	for _, tc := range []struct {
		scope       Scope
		call, query string
	}{
		{Scope{}, "CALL text_search.search_all('chunk_text_v2', $q) YIELD node, score", `"word" "second"`},
		{Exact("child"), call + "node.domain = $domain", child + text},
		{Scope{Root: "parent", Domains: []string{"child", "parent"}}, call + "node.domain IN $domains",
			"(" + child + " OR " + parent + ")" + text},
	} {
		gotCall, gotQuery, err := scopedTextQuery("chunk_text_v2", "text", "word second", tc.scope)
		if err != nil || gotCall != tc.call || gotQuery != tc.query {
			t.Errorf("scope %+v: got %q / %q (%v), want %q / %q", tc.scope, gotCall, gotQuery, err, tc.call, tc.query)
		}
	}
}
