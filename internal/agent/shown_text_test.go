package agent

import (
	"maps"
	"slices"
	"testing"
)

// The words of a JSON reply are its keys, strings and numbers, not its syntax.
func TestShownTextOfAJSONReply(t *testing.T) {
	const reply = `{"best":"L\u0061mp B\nnew","sizes":[20,true,null]}`
	words := slices.Sorted(maps.Keys(productNameWords(markResult{json: true}.shownText(reply))))
	if want := []string{"20", "b", "best", "lamp", "new", "sizes"}; !slices.Equal(words, want) {
		t.Errorf("words = %q, want %q", words, want)
	}
}
