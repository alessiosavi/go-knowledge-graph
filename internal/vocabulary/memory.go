package vocabulary

import (
	"bytes"
	"context"
	"fmt"
	"io/fs"

	"github.com/alessiosavi/go-knowledge-graph/internal/domain"
)

// MemorySource holds raw JSON fixtures by domain. Treat the input map as read-only.
type MemorySource map[string][]byte

func (s MemorySource) Load(ctx context.Context, slug string) (Vocabulary, []byte, error) {
	if err := ctx.Err(); err != nil {
		return Vocabulary{}, nil, err
	}
	if !domain.ValidDomain(slug) {
		return Vocabulary{}, nil, fmt.Errorf("invalid vocabulary domain")
	}
	raw, ok := s[slug]
	if !ok {
		return Vocabulary{}, nil, fs.ErrNotExist
	}
	return decode(slug, bytes.Clone(raw))
}
