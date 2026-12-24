//go:build unix

package vocabulary

import (
	"os"

	"golang.org/x/sys/unix"
)

func openVocabularyFile(path string) (*os.File, error) {
	// A FIFO substituted after Stat must not wait for a writer on Open.
	return os.OpenFile(path, os.O_RDONLY|unix.O_NONBLOCK, 0)
}
