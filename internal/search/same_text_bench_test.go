package search

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/alessiosavi/go-knowledge-graph/internal/graph"
)

func sameTextCandidates() ([]Hit, map[string]graph.ChunkSearchRow) {
	hits := make([]Hit, 1000)
	rows := make(map[string]graph.ChunkSearchRow, len(hits))
	body := strings.Repeat("sample passage content with words and punctuation. ", 42)[:2034]
	for i := range hits {
		id := fmt.Sprintf("chunk-%04d", i)
		hits[i] = Hit{ID: id, DocID: id, Kind: "chunk"}
		// 500 groups. The lower-ranked copy includes a comment and extra space.
		text := fmt.Sprintf("%s item %04d.", body, i%500)
		if i >= 500 {
			text = "\t" + text + " <!-- note -->"
		}
		rows[id] = graph.ChunkSearchRow{ID: id, Text: text}
	}
	return hits, rows
}

func TestSameTextGroupingTime(t *testing.T) {
	hits, rows := sameTextCandidates()
	start := time.Now()
	got := groupSameText(hits, rows)
	if elapsed := time.Since(start); elapsed > 250*time.Millisecond {
		t.Errorf("grouping took %s", elapsed)
	}
	if len(got) != 500 || got[0].SameTextTotal != 1 {
		t.Fatalf("grouped length=%d first=%+v", len(got), got[0])
	}
}

func BenchmarkSameText(b *testing.B) {
	hits, rows := sameTextCandidates()
	b.ReportAllocs()
	for b.Loop() {
		groupSameText(slices.Clone(hits), rows)
	}
}
