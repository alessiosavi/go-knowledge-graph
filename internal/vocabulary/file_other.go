//go:build !unix

package vocabulary

import "os"

func openVocabularyFile(path string) (*os.File, error) {
	return os.Open(path)
}
