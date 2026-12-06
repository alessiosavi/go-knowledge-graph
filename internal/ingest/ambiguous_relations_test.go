package ingest

import (
	"reflect"
	"slices"
	"testing"

	"github.com/alessiosavi/go-knowledge-graph/internal/extract"
)

func TestBindAmbiguousRelations(t *testing.T) {
	other := extract.Diagnostic{Type: "other"}
	for _, tc := range []struct {
		name      string
		tail      []int
		alter     func([]extract.Mention)
		existing  []extract.Candidate
		wantTail  int // -1 when withheld
		wantScore float64
	}{
		{name: "highest score", tail: []int{1, 2}, wantTail: 2, wantScore: 0.85},
		{
			name: "tie uses lowest index", tail: []int{2, 1}, wantTail: 1, wantScore: 0.85,
			alter: func(mentions []extract.Mention) { mentions[1].Score = mentions[2].Score },
		},
		{name: "mixed scope", tail: []int{3, 4}, wantTail: -1},
		{name: "one surviving candidate", tail: []int{1}, wantTail: 1, wantScore: 0.85},
		{
			name: "existing candidate", tail: []int{1, 2}, wantTail: 2, wantScore: 0.6,
			existing: []extract.Candidate{{Label: "made_by", Head: 0, Tail: 2, Score: 0.6}},
		},
		{
			name: "different spans", tail: []int{1, 2}, wantTail: -1,
			alter: func(mentions []extract.Mention) { mentions[2].Start++ },
		},
		{
			name: "different text", tail: []int{1, 2}, wantTail: -1,
			alter: func(mentions []extract.Mention) { mentions[2].Text = "Kelmora Studios" },
		},
		{name: "no surviving candidates", wantTail: -1},
		{name: "invalid index", tail: []int{1, 5}, wantTail: -1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := ambiguousRelationFixture("chunk")
			if tc.alter != nil {
				tc.alter(raw.Mentions)
			}
			diagnostic := raw.Diagnostics[0]
			diagnostic.TailCandidates = tc.tail
			raw.Diagnostics = []extract.Diagnostic{diagnostic, other}
			raw.Candidates = tc.existing
			var wantCandidates []extract.Candidate
			wantDiagnostics := []extract.Diagnostic{diagnostic, other}
			wantBound, wantWithheld := 0, 1
			if tc.wantTail >= 0 {
				wantCandidates = []extract.Candidate{{Label: "made_by", Head: 0, Tail: tc.wantTail, Score: tc.wantScore}}
				wantDiagnostics = []extract.Diagnostic{other}
				wantBound, wantWithheld = 1, 0
			}

			got, bound, withheld := bindAmbiguousRelations(raw, map[string]bool{"size": true})
			if !slices.Equal(got.Candidates, wantCandidates) || !reflect.DeepEqual(got.Diagnostics, wantDiagnostics) {
				t.Errorf("candidates = %+v, diagnostics = %+v, want %+v and %+v", got.Candidates, got.Diagnostics, wantCandidates, wantDiagnostics)
			}
			if bound != wantBound || withheld != wantWithheld {
				t.Errorf("bound = %d, withheld = %d, want %d and %d", bound, withheld, wantBound, wantWithheld)
			}
		})
	}
}
