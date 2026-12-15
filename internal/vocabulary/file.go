package vocabulary

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/alessiosavi/go-knowledge-graph/internal/domain"
)

// FileSource reads <domain>.json files from the configured directory.
type FileSource string

func (s FileSource) Load(ctx context.Context, slug string) (Vocabulary, []byte, error) {
	if err := ctx.Err(); err != nil {
		return Vocabulary{}, nil, err
	}
	if !domain.ValidDomain(slug) {
		return Vocabulary{}, nil, fmt.Errorf("invalid vocabulary domain")
	}
	raw, err := os.ReadFile(filepath.Join(string(s), slug+".json"))
	if err != nil {
		return Vocabulary{}, nil, err
	}
	return decode(slug, raw)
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
