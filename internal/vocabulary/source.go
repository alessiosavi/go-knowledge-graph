package vocabulary

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"unicode/utf8"
)

// Source loads a domain vocabulary and returns the original bytes, including
// when decoding or validation fails. A missing vocabulary returns fs.ErrNotExist.
type Source interface {
	Load(ctx context.Context, domain string) (Vocabulary, []byte, error)
}

func decode(domain string, raw []byte) (Vocabulary, []byte, error) {
	if !utf8.Valid(raw) {
		return Vocabulary{}, raw, fmt.Errorf("vocabulary JSON must be UTF-8")
	}
	var v Vocabulary
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&v); err != nil {
		return Vocabulary{}, raw, fmt.Errorf("decode vocabulary: %w", err)
	}
	if err := decoder.Decode(new(json.RawMessage)); err != io.EOF {
		return Vocabulary{}, raw, fmt.Errorf("vocabulary must contain exactly one JSON object")
	}
	if v.Domain != domain {
		return Vocabulary{}, raw, fmt.Errorf("vocabulary domain does not match the requested domain")
	}
	if err := Validate(v); err != nil {
		return Vocabulary{}, raw, err
	}
	return v, raw, nil
}
