package vocabulary

import (
	"strings"

	"github.com/alessiosavi/GoGPUtils/textnorm"
)

var (
	removeAccents = textnorm.New().SanitizeUTF8().RemoveAccents()
	hyphenSpaces  = strings.NewReplacer("-", " ", "‐", " ", "‑", " ")
)

// Fold lowercases vocabulary phrases and input, removes accents, and treats
// hyphens as spaces. Whitespace is collapsed to a single space between words.
func Fold(text string) string {
	text, _ = removeAccents.Run(strings.ToLower(text))
	return strings.Join(strings.Fields(hyphenSpaces.Replace(text)), " ")
}
