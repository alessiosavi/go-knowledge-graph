package ingest

import (
	"slices"

	"github.com/alessiosavi/go-knowledge-graph/internal/graph"
)

func writtenFactWinners(facts []graph.FactUpsert, suppressed []int) []int {
	winners := graph.FactWinnerIndices(facts)
	if len(suppressed) == 0 {
		return winners
	}
	rejected := make(map[int]bool, len(suppressed))
	for _, i := range suppressed {
		rejected[i] = true
	}
	return slices.DeleteFunc(winners, func(i int) bool { return rejected[i] })
}
