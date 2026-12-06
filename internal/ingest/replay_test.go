package ingest

import (
	"reflect"
	"slices"
	"testing"

	"github.com/alessiosavi/go-knowledge-graph/internal/config"
	"github.com/alessiosavi/go-knowledge-graph/internal/extract"
	"github.com/alessiosavi/go-knowledge-graph/internal/graph"
)

func TestAssessReplayBindsAmbiguousRelation(t *testing.T) {
	chunk := graph.Chunk{ID: "catalogue-chunk", Text: ambiguousRelationText}
	raw := ambiguousRelationFixture(chunk.ID)
	existing := extract.Candidate{Label: "available_as", Head: 0, Tail: 3, Score: 0.9}
	spare := extract.Candidate{Label: "sentinel"}
	backing := []extract.Candidate{existing, spare}
	raw.Candidates = backing[:1]
	diagnostics := slices.Clone(raw.Diagnostics)
	preset := CheckedPreset{Entities: []extract.Label{{Name: "size", Scope: "document"}}}

	result := AssessReplay(config.IngestConfig{}, preset, graph.Document{ID: "catalogue-doc"}, chunk, raw, "test", WriteMode{Hygiene: true}, true)
	if len(result.Occurrences) != 2 || len(result.Winners) != 2 {
		t.Errorf("occurrences = %+v, winners = %+v, want existing and made_by only", result.Occurrences, result.Winners)
	} else if got := result.Occurrences[1]; got.Relation != "made_by" || got.Head.Type != "product" || got.Tail.Type != "brand" || got.Score != 0.85 || got.Disposition != "kept" || !got.StoredWinner {
		t.Errorf("occurrence = %+v, want kept made_by using the brand mention", got)
	}
	if !slices.Equal(backing, []extract.Candidate{existing, spare}) || !reflect.DeepEqual(raw.Diagnostics, diagnostics) {
		t.Errorf("replay modified raw provider slices: candidates = %+v, diagnostics = %+v", backing, raw.Diagnostics)
	}
}

func TestAssessReplayKeepsStrongestAmbiguousRelation(t *testing.T) {
	chunk := graph.Chunk{ID: "catalogue-chunk", Text: ambiguousRelationText}
	raw := ambiguousRelationFixture(chunk.ID)
	weak := raw.Diagnostics[0]
	weak.Score = 0.08
	raw.Diagnostics = []extract.Diagnostic{weak, raw.Diagnostics[0]}
	cfg := config.IngestConfig{StoreFloor: 0.15, AssertFloor: 0.5}

	got := AssessReplay(cfg, CheckedPreset{}, graph.Document{ID: "catalogue-doc"}, chunk, raw, "test", WriteMode{Hygiene: true}, true)
	if len(got.Winners) != 1 || got.Winners[0].Rel != "made_by" || got.Winners[0].Confidence != 0.85 {
		t.Fatalf("winners = %+v, want one made_by winner at 0.85", got.Winners)
	}
}
