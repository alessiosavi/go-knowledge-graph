//go:build unix

package vocabulary

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestVocabularyFileSourceRejectsNonRegularTargets(t *testing.T) {
	for _, target := range []string{"fifo", "link_to_fifo", "directory", "link_to_directory"} {
		t.Run(target, func(t *testing.T) {
			dir := t.TempDir()
			domain := validVocabulary().Domain
			path := filepath.Join(dir, domain+".json")
			targetPath := path
			if target == "link_to_fifo" || target == "link_to_directory" {
				targetPath = filepath.Join(dir, "target")
				if err := os.Symlink(targetPath, path); err != nil {
					t.Fatal(err)
				}
			}
			if target == "fifo" || target == "link_to_fifo" {
				if err := unix.Mkfifo(targetPath, 0600); err != nil {
					t.Fatal(err)
				}
			} else if err := os.Mkdir(targetPath, 0700); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			done := make(chan error, 1)
			go func() {
				_, _, err := FileSource(dir).Load(ctx, domain)
				done <- err
			}()
			select {
			case err := <-done:
				if err == nil {
					t.Fatal("Load accepted a non-regular file")
				}
			case <-ctx.Done():
				// Unblock a regressed FIFO reader before returning from the test.
				if target == "fifo" || target == "link_to_fifo" {
					if f, err := os.OpenFile(targetPath, os.O_RDWR|unix.O_NONBLOCK, 0); err == nil {
						f.Close()
					}
				}
				t.Fatal("Load blocked opening a non-regular file")
			}
		})
	}
}
