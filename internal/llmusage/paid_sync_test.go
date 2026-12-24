//go:build darwin || dragonfly || freebsd || linux || netbsd || openbsd || solaris

package llmusage

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
)

func TestPaidFilesRequireParentSync(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can open the write-only directory")
	}
	for name, create := range map[string]func(string) error{
		"stop": func(path string) error {
			return WriteEvalStopFile(path, "fixture", &RateLimitStop{Status: 429})
		},
		"embeddings": func(path string) error {
			tr, err := OpenEmbeddingTransport(t.Context(), path, "1", "1", "fixture", true)
			if tr != nil {
				_ = tr.Close()
			}
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "fixture.jsonl")
			if name == "embeddings" {
				if err := os.WriteFile(path, nil, 0600); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.Chmod(dir, 0300); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(dir, 0700) })
			if err := create(path); !errors.Is(err, fs.ErrPermission) {
				t.Fatalf("creation in write-only directory must report parent sync failure: %v", err)
			}
			if _, err := os.Stat(path); err != nil {
				t.Fatalf("create failed before parent sync: %v", err)
			}
		})
	}
}
