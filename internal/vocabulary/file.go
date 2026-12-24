package vocabulary

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/alessiosavi/go-knowledge-graph/internal/domain"
)

const maxVocabularyFileBytes = 256 << 10

var errVocabularyFileTooLarge = errors.New("vocabulary file exceeds 256 KiB")

// FileSource reads <domain>.json files from the configured directory.
type FileSource string

func (s FileSource) Load(ctx context.Context, slug string) (Vocabulary, []byte, error) {
	return LoadFile(ctx, filepath.Join(string(s), slug+".json"), slug)
}

// LoadFile reads an explicitly staged vocabulary using the startup loader's
// size limit and validation. It returns the original bytes for fingerprinting.
func LoadFile(ctx context.Context, path, slug string) (Vocabulary, []byte, error) {
	if err := ctx.Err(); err != nil {
		return Vocabulary{}, nil, err
	}
	if !domain.ValidDomain(slug) {
		return Vocabulary{}, nil, fmt.Errorf("invalid vocabulary domain")
	}
	info, err := os.Stat(path)
	if err != nil {
		return Vocabulary{}, nil, err
	}
	if err := checkVocabularyFile(info); err != nil {
		return Vocabulary{}, nil, err
	}
	f, err := openVocabularyFile(path)
	if err != nil {
		return Vocabulary{}, nil, err
	}
	defer f.Close()
	// The path may have been replaced between Stat and Open.
	info, err = f.Stat()
	if err != nil {
		return Vocabulary{}, nil, err
	}
	if err := checkVocabularyFile(info); err != nil {
		return Vocabulary{}, nil, err
	}
	raw, err := io.ReadAll(io.LimitReader(f, maxVocabularyFileBytes+1))
	if err != nil {
		return Vocabulary{}, nil, err
	}
	if len(raw) > maxVocabularyFileBytes {
		return Vocabulary{}, nil, errVocabularyFileTooLarge
	}
	if err := ctx.Err(); err != nil {
		return Vocabulary{}, raw, err
	}
	return decode(slug, raw)
}

func checkVocabularyFile(info os.FileInfo) error {
	if !info.Mode().IsRegular() {
		return fmt.Errorf("vocabulary file must be a regular file")
	}
	if info.Size() > maxVocabularyFileBytes {
		return errVocabularyFileTooLarge
	}
	return nil
}

// Domains lists vocabulary filenames in directory order.
func (s FileSource) Domains() ([]string, error) {
	entries, err := os.ReadDir(string(s))
	if err != nil {
		return nil, err
	}
	var domains []string
	for _, entry := range entries {
		if slug, ok := strings.CutSuffix(entry.Name(), ".json"); ok && !entry.IsDir() {
			domains = append(domains, slug)
		}
	}
	return domains, nil
}
