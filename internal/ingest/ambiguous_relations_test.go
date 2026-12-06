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
		name             string
		tail             []int
		alter            func([]extract.Mention)
		existing         []extract.Candidate
		diagnosticScores []float64
		wantTail         int // -1 when withheld
		wantScore        float64
	}{
		{name: "highest score", tail: []int{1, 2}, wantTail: 2, wantScore: 0.85},
		{
			name: "tie uses lowest index", tail: []int{2, 1}, wantTail: 1, wantScore: 0.85,
			alter: func(mentions []extract.Mention) { mentions[1].Score = mentions[2].Score },
		},
		{name: "mixed scope", tail: []int{3, 4}, wantTail: -1},
		{name: "one surviving candidate", tail: []int{1}, wantTail: 1, wantScore: 0.85},
		{
			name: "stronger diagnostic", tail: []int{1, 2}, wantTail: 2, wantScore: 0.85,
			existing: []extract.Candidate{{Label: "made_by", Head: 0, Tail: 2, Score: 0.6}},
		},
		{
			name: "stronger existing candidate", tail: []int{1, 2}, wantTail: 2, wantScore: 0.9,
			existing: []extract.Candidate{{Label: "made_by", Head: 0, Tail: 2, Score: 0.9}},
		},
		{
			name: "duplicate diagnostics weak first", tail: []int{1, 2}, wantTail: 2, wantScore: 0.85,
			diagnosticScores: []float64{0.08, 0.85},
		},
		{
			name: "duplicate diagnostics strong first", tail: []int{1, 2}, wantTail: 2, wantScore: 0.85,
			diagnosticScores: []float64{0.85, 0.08},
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
			if len(tc.diagnosticScores) == 0 {
				tc.diagnosticScores = []float64{diagnostic.Score}
			}
			raw.Diagnostics = nil
			for _, score := range tc.diagnosticScores {
				diagnostic.Score = score
				raw.Diagnostics = append(raw.Diagnostics, diagnostic)
			}
			raw.Diagnostics = append(raw.Diagnostics, other)
			raw.Candidates = tc.existing
			originalCandidates := slices.Clone(raw.Candidates)
			originalDiagnostics := slices.Clone(raw.Diagnostics)
			var wantCandidates []extract.Candidate
			wantDiagnostics := originalDiagnostics
			wantBound, wantWithheld := 0, len(tc.diagnosticScores)
			if tc.wantTail >= 0 {
				wantCandidates = []extract.Candidate{{Label: "made_by", Head: 0, Tail: tc.wantTail, Score: tc.wantScore}}
				wantDiagnostics = []extract.Diagnostic{other}
				wantBound, wantWithheld = len(tc.diagnosticScores), 0
			}

			got, bound, withheld := BindAmbiguousRelations(raw, []extract.Label{{Name: "size", Scope: "document"}})
			if !slices.Equal(got.Candidates, wantCandidates) || !reflect.DeepEqual(got.Diagnostics, wantDiagnostics) {
				t.Errorf("candidates = %+v, diagnostics = %+v, want %+v and %+v", got.Candidates, got.Diagnostics, wantCandidates, wantDiagnostics)
			}
			if bound != wantBound || withheld != wantWithheld {
				t.Errorf("bound = %d, withheld = %d, want %d and %d", bound, withheld, wantBound, wantWithheld)
			}
			if !slices.Equal(raw.Candidates, originalCandidates) || !reflect.DeepEqual(raw.Diagnostics, originalDiagnostics) {
				t.Errorf("binding modified raw provider slices: candidates = %+v, diagnostics = %+v", raw.Candidates, raw.Diagnostics)
			}
		})
	}
}
