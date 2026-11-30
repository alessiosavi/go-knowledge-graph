package agent

import (
	"context"
	"reflect"
	"testing"

	"github.com/alessiosavi/go-knowledge-graph/internal/graph"
)

func TestEnsureAnswerScopeFallsBackToExactDomain(t *testing.T) {
	got := requestScope(ensureAnswerScope(context.Background(), "codice-penale"))
	if want := graph.Exact("codice-penale"); !reflect.DeepEqual(got, want) {
		t.Fatalf("scope without caller scope = %+v, want %+v", got, want)
	}
	parent := graph.Scope{Root: "norme-italiane", Domains: []string{"codice-civile", "codice-penale", "norme-italiane"}}
	got = requestScope(ensureAnswerScope(withScope(context.Background(), parent), "norme-italiane"))
	if !reflect.DeepEqual(got, parent) {
		t.Fatalf("installed scope = %+v, want %+v", got, parent)
	}
}
