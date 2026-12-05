package graph

import (
	"context"
	"fmt"
	"strings"
)

// uniqueConstraints is the schema gkg bootstraps on every serve start and
// via `gkg migrate`.
var uniqueConstraints = []struct {
	Label string
	Prop  string
}{
	{"Document", "id"},
	{"Chunk", "id"},
	{"Entity", "key"},
	// Every MergedEntity row carries both old_id and old_key. The merge
	// writer (T4) supplies both because uniqueness permits missing properties.
	{"MergedEntity", "old_id"},
	{"MergedEntity", "old_key"},
	{"GkgMeta", "id"},
	{"JudgeVerdict", "key"},
	{"FactCandidate", "id"},
	{"Domain", "id"},
	{"DomainOp", "op_id"},
	{"JudgeLease", "id"},
	{"FeatureRegistry", "rev"},
	{"FeatureRev", "key"},
	{"ProductRelease", "id"},
	// ProductStore text projection properties are optional. Only an import
	// sets text_version=1 to mark a complete projection. text_count counts
	// distinct ProductText nodes and text_edge_count counts HAS_TEXT edges.
	// text_bytes sums the bytes of those distinct texts and all edge keys.
	{"ProductStore", "store"},
	{"Product", "id"},
	{"ProductVariant", "id"},
	{"ProductRef", "id"},
	{"ProductText", "id"},
	{"TextVec", "id"},
}

// secondaryIndexes are non-unique label-property indexes bootstrapped for
// query performance (document identity, chunk exact-key lookups, entity id
// lookups from the embedding write path).
//
// Memgraph unique constraints do not create an index, unlike Neo4j: every
// `{id: $id}` / `{key: $key}` lookup on a constrained property is a label
// scan unless it has its own index. Document(id), Chunk(id) and
// Entity(key) are the hot lookup properties (search joins, entity views,
// traversal evidence). Per-document chunk reads go through HAS_CHUNK from
// the indexed Document(id), so Chunk(doc_id) needs no index.
var secondaryIndexes = []struct {
	Label string
	Props []string
}{
	{"Document", []string{"source_kind", "source"}},
	{"Document", []string{"id"}},
	{"Document", []string{"domain"}},
	{"Document", []string{"decoder_input_sha256"}},
	{"Chunk", []string{"exact_key"}},
	{"Chunk", []string{"id"}},
	{"Chunk", []string{"domain"}},
	{"Entity", []string{"id"}},
	{"Entity", []string{"key"}},
	{"Entity", []string{"name_key"}},
	{"MergedEntity", []string{"old_id"}},
	{"MergedEntity", []string{"old_key"}},
	{"MergedEntity", []string{"survivor_id"}},
	{"GkgMeta", []string{"id"}},
	{"Domain", []string{"id"}},
	{"DomainOp", []string{"op_id"}},
	{"DomainDecision", []string{"op_id"}},
	{"JudgeVerdict", []string{"key"}},
	{"JudgeVerdict", []string{"doc_id"}},
	{"FactCandidate", []string{"id"}},
	{"JudgeLease", []string{"id"}},
	{"FactCandidate", []string{"doc_id"}},
	{"FactCandidate", []string{"chunk_id"}},
	{"FactCandidate", []string{"head_key"}},
	{"FactCandidate", []string{"tail_key"}},
	{"RejectedFact", []string{"head_key"}},
	{"RejectedFact", []string{"tail_key"}},
	{"RejectedFact", []string{"doc_id"}},
	{"FeatureRegistry", []string{"rev"}},
	{"FeatureRev", []string{"key"}},
	{"FeatureRev", []string{"id"}},
	{"ProductRelease", []string{"id"}},
	{"ProductStore", []string{"store"}},
	{"ProductStore", []string{"domain"}},
	{"Product", []string{"id"}},
	{"ProductVariant", []string{"id"}},
	{"ProductVariant", []string{"store"}},
	{"ProductRef", []string{"id"}},
	{"Product", []string{"store", "product_id"}},
	{"Product", []string{"domain"}},
	{"ProductText", []string{"id"}},
	{"ProductText", []string{"vec_id"}},
	{"ProductText", []string{"store"}},
	{"TextVec", []string{"id"}},
	{"TextVec", []string{"vec_id"}},
	{"TextVec", []string{"space"}},
}

// textIndexes are the Tantivy text indexes backing search.Query.
var textIndexes = []struct {
	Name  string
	Label string
	Props []string
}{
	{"entity_text_v2", "Entity", []string{"name", "domain_tok"}},
	{"chunk_text_v2", "Chunk", []string{"text", "domain_tok"}},
}

// Bootstrap creates the schema idempotently. Memgraph has no documented
// IF NOT EXISTS for constraints, so existence is checked first and an
// already-exists error from a concurrent creator is tolerated.
func (s *Store) Bootstrap(ctx context.Context) error {
	// Refuse rollback binaries before any cleanup or schema manipulation.
	if _, err := s.ExtractionSchemaCurrent(ctx); err != nil {
		return err
	}
	// Pre-constraint cleanup: concurrent writers could have created
	// duplicate :GkgMeta marker nodes before the unique constraint existed;
	// the constraint DDL would then fail on the dirty data.
	if err := s.dedupeGkgMeta(ctx); err != nil {
		return err
	}
	for _, c := range uniqueConstraints {
		ok, err := s.constraintExists(ctx, c.Label, c.Prop)
		if err != nil {
			return fmt.Errorf("graph: inspect constraints: %w", err)
		}
		if ok {
			continue
		}
		ddl := fmt.Sprintf("CREATE CONSTRAINT ON (n:%s) ASSERT n.%s IS UNIQUE", c.Label, c.Prop)
		if err := s.runAuto(ctx, ddl, nil); err != nil {
			if strings.Contains(err.Error(), "already exists") {
				continue
			}
			return fmt.Errorf("graph: create constraint (%s).%s: %w", c.Label, c.Prop, err)
		}
	}
	if err := s.ensureIndexes(ctx); err != nil {
		return err
	}
	if err := s.EnsureTextIndexes(ctx); err != nil {
		return err
	}
	return s.markEmptyExtractionSchema(ctx)
}

// dedupeGkgMeta removes duplicate :GkgMeta nodes (same id) so the unique
// constraint can be created on databases written before it existed. The
// surviving node is arbitrary; the marker is a single-key value.
func (s *Store) dedupeGkgMeta(ctx context.Context) error {
	err := s.runAuto(ctx, `
MATCH (m:GkgMeta)
WHERE m.id IS NOT NULL
WITH m.id AS id, collect(m) AS nodes
WHERE size(nodes) > 1
UNWIND tail(nodes) AS dup
DELETE dup`, nil)
	if err != nil {
		return fmt.Errorf("graph: dedupe gkg meta: %w", err)
	}
	return nil
}

// EnsureTextIndexes creates the v2 Tantivy text indexes and then drops the
// legacy pair idempotently (also invoked by Bootstrap). Text index DDL is
// schema manipulation, so it runs in autocommit transactions like constraints.
func (s *Store) EnsureTextIndexes(ctx context.Context) error {
	if err := s.orderTextIndexProperties(ctx); err != nil {
		return err
	}
	for _, ix := range textIndexes {
		ok, err := s.textIndexExists(ctx, ix.Name, ix.Label, ix.Props)
		if err != nil {
			return fmt.Errorf("graph: inspect text indexes: %w", err)
		}
		if ok {
			continue
		}
		ddl := fmt.Sprintf("CREATE TEXT INDEX %s ON :%s(%s)", ix.Name, ix.Label, strings.Join(ix.Props, ", "))
		if err := s.runAuto(ctx, ddl, nil); err != nil {
			if strings.Contains(err.Error(), "already exists") {
				continue
			}
			return fmt.Errorf("graph: create text index %s: %w", ix.Name, err)
		}
	}
	// Both replacements must exist before dropping either legacy index.
	recs, err := s.runRead(ctx, "SHOW INDEX INFO", nil)
	if err != nil {
		return fmt.Errorf("graph: inspect legacy text indexes: %w", err)
	}
	for _, name := range []string{"chunk_text", "entity_text"} {
		for _, r := range recs {
			typ, _ := r.Get("index type")
			if !strings.Contains(fmt.Sprint(typ), "name: "+name+")") {
				continue
			}
			if err := s.runAuto(ctx, "DROP TEXT INDEX "+name, nil); err != nil {
				// A concurrent bootstrap may have dropped it since inspection.
				current, inspectErr := s.runRead(ctx, "SHOW INDEX INFO", nil)
				if inspectErr != nil {
					return fmt.Errorf("graph: drop legacy text index %s: %w (recheck failed: %v)", name, err, inspectErr)
				}
				for _, index := range current {
					typ, _ := index.Get("index type")
					if strings.Contains(fmt.Sprint(typ), "name: "+name+")") {
						return fmt.Errorf("graph: drop legacy text index %s: %w", name, err)
					}
				}
			}
			break
		}
	}

	return nil
}

// textIndexExists reports whether a text index *with the expected name*
// over exactly props exists on the label, per SHOW INDEX INFO (the name
// rides inside the index-type value: "label_text (name: entity_text_v2)").
func (s *Store) textIndexExists(ctx context.Context, name, label string, props []string) (bool, error) {
	recs, err := s.runRead(ctx, "SHOW INDEX INFO", nil)
	if err != nil {
		return false, err
	}
	for _, r := range recs {
		typ, _ := r.Get("index type")
		typStr := fmt.Sprint(typ)
		if !strings.Contains(strings.ToLower(typStr), "text") {
			continue
		}
		if !strings.Contains(typStr, "name: "+name+")") {
			continue
		}
		l, _ := r.Get("label")
		if fmt.Sprint(l) != label {
			continue
		}
		p, ok := r.Get("property")
		if !ok {
			p, _ = r.Get("properties")
		}
		if propsMatch(p, props) {
			return true, nil
		}
	}
	return false, nil
}

// ensureIndexes creates the secondary indexes idempotently.
func (s *Store) ensureIndexes(ctx context.Context) error {
	for _, ix := range secondaryIndexes {
		if err := s.ensureIndex(ctx, ix.Label, ix.Props); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) ensureIndex(ctx context.Context, label string, props []string) error {
	ok, err := s.indexExists(ctx, label, props)
	if err != nil {
		return fmt.Errorf("graph: inspect indexes: %w", err)
	}
	if ok {
		return nil
	}
	ddl := fmt.Sprintf("CREATE INDEX ON :%s(%s)", label, strings.Join(props, ", "))
	if err := s.runAuto(ctx, ddl, nil); err != nil && !strings.Contains(err.Error(), "already exists") {
		return fmt.Errorf("graph: create index on (%s) %v: %w", label, props, err)
	}
	return nil
}

// indexExists reports whether a label index on exactly props exists, using
// SHOW INDEX INFO.
func (s *Store) indexExists(ctx context.Context, label string, props []string) (bool, error) {
	recs, err := s.runRead(ctx, "SHOW INDEX INFO", nil)
	if err != nil {
		return false, err
	}
	for _, r := range recs {
		l, _ := r.Get("label")
		if fmt.Sprint(l) != label {
			continue
		}
		// SHOW INDEX INFO names the column "property" (singular);
		// tolerate "properties" for version drift.
		p, ok := r.Get("property")
		if !ok {
			p, _ = r.Get("properties")
		}
		if propsMatch(p, props) {
			return true, nil
		}
	}
	return false, nil
}

// propsMatch reports whether a schema row names exactly the requested
// properties, in any order. The column shape varies by version.
func propsMatch(v any, props []string) bool {
	var list []string
	switch t := v.(type) {
	case string:
		list = []string{t}
	case []any:
		for _, e := range t {
			list = append(list, fmt.Sprint(e))
		}
	case []string:
		list = t
	}
	if len(list) != len(props) {
		return false
	}
	set := make(map[string]bool, len(list))
	for _, e := range list {
		set[e] = true
	}
	for _, p := range props {
		if !set[p] {
			return false
		}
	}
	return true
}

// constraintExists reports whether a label+property *unique* constraint
// already exists, using SHOW CONSTRAINT INFO. Rows of other constraint
// types (exists, data-type) and composite unique constraints do not enforce
// uniqueness on the requested property by itself.
func (s *Store) constraintExists(ctx context.Context, label, prop string) (bool, error) {
	recs, err := s.runRead(ctx, "SHOW CONSTRAINT INFO", nil)
	if err != nil {
		return false, err
	}
	for _, r := range recs {
		typ, _ := r.Get("constraint type")
		if !strings.Contains(fmt.Sprint(typ), "unique") {
			continue
		}
		l, _ := r.Get("label")
		if fmt.Sprint(l) != label {
			continue
		}
		p, _ := r.Get("properties")
		if propsMatch(p, []string{prop}) {
			return true, nil
		}
	}
	return false, nil
}

// orderTextIndexProperties makes Memgraph assign property ids to text and
// name before domain_tok. Memgraph 3.14 silently leaves a text-index
// property unindexed when it is declared after a property with a higher
// internal id (ids follow first use of a property name). On a fresh
// database, creating entity_text_v2 first would give domain_tok a lower id
// than text, and chunk_text_v2 would then never index domain_tok. This
// cheap indexed read references the names in the required order; on an
// existing graph text and name are already older than domain_tok.
func (s *Store) orderTextIndexProperties(ctx context.Context) error {
	if _, err := s.runRead(ctx, `
MATCH (n:Chunk {id: '__gkg_property_order__'})
WHERE n.text IS NULL OR n.name IS NULL OR n.domain_tok IS NULL
RETURN count(n) AS n`, nil); err != nil {
		return fmt.Errorf("graph: order text index properties: %w", err)
	}
	return nil
}
