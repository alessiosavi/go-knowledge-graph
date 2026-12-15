package vocabulary

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

func TestSourceContract(t *testing.T) {
	for _, source := range []struct {
		name string
		new  func(*testing.T, string, []byte) Source
	}{
		{"file", func(t *testing.T, domain string, raw []byte) Source {
			dir := t.TempDir()
			if raw != nil {
				if err := os.WriteFile(filepath.Join(dir, domain+".json"), raw, 0600); err != nil {
					t.Fatal(err)
				}
			}
			return FileSource(dir)
		}},
		{"memory", func(_ *testing.T, domain string, raw []byte) Source {
			if raw == nil {
				return MemorySource(nil)
			}
			return MemorySource(map[string][]byte{domain: raw})
		}},
	} {
		t.Run(source.name, func(t *testing.T) {
			fixture := validVocabulary()
			raw := vocabularyJSON(t, fixture)
			t.Run("valid", func(t *testing.T) {
				raw := append(bytes.Clone(raw), '\n')
				s := source.new(t, fixture.Domain, raw)
				got, bytesRead, err := s.Load(t.Context(), fixture.Domain)
				if err != nil || !bytes.Equal(bytesRead, raw) || !reflect.DeepEqual(got, fixture) {
					t.Fatalf("Load = %+v, %q, %v", got, bytesRead, err)
				}
			})
			t.Run("missing", func(t *testing.T) {
				_, raw, err := source.new(t, fixture.Domain, nil).Load(t.Context(), fixture.Domain)
				if !errors.Is(err, fs.ErrNotExist) || raw != nil {
					t.Fatalf("missing Load = %q, %v", raw, err)
				}
			})
			invalid := map[string][]byte{
				"invalid_json":  []byte(`{"domain":`),
				"trailing_json": append(bytes.Clone(raw), []byte(` {}`)...),
			}
			for name, mutate := range invalidVocabularyCases() {
				v := validVocabulary()
				mutate(&v)
				invalid[name] = vocabularyJSON(t, v)
			}
			for name, raw := range invalid {
				t.Run(name, func(t *testing.T) {
					s := source.new(t, fixture.Domain, raw)
					_, bytesRead, err := s.Load(t.Context(), fixture.Domain)
					if err == nil || !bytes.Equal(bytesRead, raw) {
						t.Fatalf("invalid Load = %q, %v", bytesRead, err)
					}
				})
			}
			t.Run("domain_mismatch", func(t *testing.T) {
				_, _, err := source.new(t, "fixture-other", raw).Load(t.Context(), "fixture-other")
				if err == nil {
					t.Fatal("Load accepted a vocabulary for another domain")
				}
			})
		})
	}
}

func TestVocabularyFileSourceSizeLimit(t *testing.T) {
	const limit = 256 << 10
	v := validVocabulary()
	path := filepath.Join(t.TempDir(), v.Domain+".json")
	source := FileSource(filepath.Dir(path))
	encoded := vocabularyJSON(t, v)
	atLimit := append(encoded, bytes.Repeat([]byte(" "), limit-len(encoded))...)
	if err := os.WriteFile(path, atLimit, 0600); err != nil {
		t.Fatal(err)
	}
	_, raw, err := source.Load(t.Context(), v.Domain)
	if err != nil || !bytes.Equal(raw, atLimit) {
		t.Fatalf("Load at size limit: read %d bytes, error %v", len(raw), err)
	}
	if err := os.WriteFile(path, append(atLimit, ' '), 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	_, raw, err = source.Load(ctx, v.Domain)
	if err == nil || raw != nil || ctx.Err() != nil {
		t.Fatalf("oversized Load: read %d bytes, error %v, context %v", len(raw), err, ctx.Err())
	}
}

func vocabularyJSON(t *testing.T, v Vocabulary) []byte {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}
