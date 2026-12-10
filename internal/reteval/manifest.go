package reteval

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/alessiosavi/go-knowledge-graph/internal/graph"
)

type GoldHit struct {
	ChunkID string `json:"chunk_id"`
	Source  string `json:"source"`
}

type ManifestRow struct {
	ID          string      `json:"id"`
	Question    string      `json:"question,omitempty"`
	Domain      string      `json:"domain,omitempty"`
	Anchors     [][]GoldHit `json:"anchors,omitempty"`
	ItemStarts  []int       `json:"item_starts,omitempty"`
	CrossDomain []string    `json:"cross_domain,omitempty"`
}

type Manifest struct {
	Schema     int               `json:"schema"`
	SnapshotID string            `json:"snapshot_id"`
	GoldHash   string            `json:"gold_sha256"`
	Domain     string            `json:"domain,omitempty"`
	ExactScope bool              `json:"exact_scope"`
	Rows       []ManifestRow     `json:"rows"`
	Invalid    map[string]string `json:"invalid,omitempty"`
}

func LoadManifest(path string) (Manifest, error) {
	var m Manifest
	data, err := os.ReadFile(path)
	if err == nil {
		err = json.Unmarshal(data, &m)
	}
	if err != nil {
		return Manifest{}, fmt.Errorf("reteval: read manifest: %w", err)
	}
	_, err = m.index()
	return m, err
}

func prepareRunSet(set QuestionSet, opt Options) (QuestionSet, error) {
	if opt.Domain != "" && !graph.ValidDomain(opt.Domain) {
		return QuestionSet{}, errors.New("reteval: invalid domain slug")
	}
	set, err := prepare(set)
	if err != nil {
		return QuestionSet{}, err
	}
	if opt.Domain != "" {
		for i := range set.Questions {
			set.Questions[i].Domain = opt.Domain
		}
	}
	return set, nil
}

func contentHash(v any) (string, error) {
	data, err := json.Marshal(v)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%x", sha256.Sum256(data)), nil
}

// Validate freezes the rows that can be scored and records every bad anchor
// before running either arm. It uses no query embedder or agent.
func Validate(ctx context.Context, st GoldStore, set QuestionSet, opt Options) (Manifest, error) {
	if strings.TrimSpace(opt.SnapshotID) == "" {
		return Manifest{}, errors.New("reteval: snapshot id is required")
	}
	set, err := prepareRunSet(set, opt)
	if err != nil {
		return Manifest{}, err
	}
	hash, err := contentHash(set)
	if err != nil {
		return Manifest{}, err
	}
	m := Manifest{Schema: 1, SnapshotID: opt.SnapshotID, GoldHash: hash, Domain: opt.Domain, ExactScope: opt.ExactScope,
		Rows: []ManifestRow{}, Invalid: map[string]string{}}
	scopes := make(map[string]graph.Scope)
	for _, q := range set.Questions {
		if err := ctx.Err(); err != nil {
			return Manifest{}, err
		}
		scope, err := questionScope(ctx, st, q.Domain, opt.ExactScope, scopes)
		if err != nil {
			return Manifest{}, err
		}
		row, problem, err := resolveGold(ctx, st, q, scope, set.Schema == 2, true)
		if err != nil {
			return Manifest{}, fmt.Errorf("reteval: question %s: %w", q.ID, err)
		}
		if problem != "" {
			m.Invalid[q.ID] = problem
			continue
		}
		row.Question, row.Domain = q.Question, q.Domain
		m.Rows = append(m.Rows, row)
	}
	return m, nil
}

// CheckFamilyDisjoint rejects shared anchored document families in validated manifests.
func CheckFamilyDisjoint(a, b Manifest, partSuffix string) error {
	familyKey, err := documentFamilyKey(partSuffix)
	if err != nil {
		return err
	}
	families := make(map[string]string)
	for _, row := range a.Rows {
		for _, matches := range row.Anchors {
			families[familyKey(matches[0])] = row.ID
		}
	}
	for _, row := range b.Rows {
		for _, matches := range row.Anchors {
			key := familyKey(matches[0])
			if other, ok := families[key]; ok {
				return fmt.Errorf("reteval: document family %q occurs in both manifests (rows %q and %q)", key, other, row.ID)
			}
		}
	}
	return nil
}

func questionScope(ctx context.Context, st GoldStore, domain string, exact bool, scopes map[string]graph.Scope) (graph.Scope, error) {
	if scope, ok := scopes[domain]; ok {
		return scope, nil
	}
	scope := graph.Exact(domain)
	if !exact && domain != "" {
		var err error
		scope, err = st.ResolveScope(ctx, domain)
		if err != nil {
			return graph.Scope{}, fmt.Errorf("reteval: %s scope: %w", domain, err)
		}
	}
	scopes[domain] = scope
	return scope, nil
}

func (m Manifest) index() (map[string]ManifestRow, error) {
	if m.Schema != 1 || strings.TrimSpace(m.SnapshotID) == "" || m.GoldHash == "" {
		return nil, errors.New("reteval: invalid manifest schema, snapshot id or gold hash")
	}
	if m.Domain != "" && !graph.ValidDomain(m.Domain) {
		return nil, errors.New("reteval: invalid manifest domain")
	}
	rows := make(map[string]ManifestRow, len(m.Rows))
	for _, row := range m.Rows {
		_, duplicate := rows[row.ID]
		if strings.TrimSpace(row.ID) == "" || duplicate || m.Invalid[row.ID] != "" {
			return nil, fmt.Errorf("reteval: invalid or duplicate manifest row %q", row.ID)
		}
		if row.Question != "" && ((row.Domain != "" && !graph.ValidDomain(row.Domain)) || (m.Domain != "" && row.Domain != m.Domain)) {
			return nil, fmt.Errorf("reteval: inconsistent manifest domain for row %q", row.ID)
		}
		for _, anchor := range row.Anchors {
			if len(anchor) != 1 || anchor[0].ChunkID == "" {
				return nil, fmt.Errorf("reteval: manifest row %q has an unresolved or ambiguous anchor", row.ID)
			}
		}
		last := -1
		for _, start := range row.ItemStarts {
			if start <= last || start >= len(row.Anchors) {
				return nil, fmt.Errorf("reteval: manifest row %q has invalid item anchors", row.ID)
			}
			last = start
		}
		rows[row.ID] = row
	}
	return rows, nil
}

func (m Manifest) forRun(set QuestionSet, opt Options) (map[string]ManifestRow, string, error) {
	hash, err := contentHash(set)
	if err != nil {
		return nil, "", err
	}
	switch {
	case opt.SnapshotID != m.SnapshotID:
		return nil, "", errors.New("reteval: snapshot id differs from manifest")
	case opt.Domain != m.Domain || opt.ExactScope != m.ExactScope:
		return nil, "", errors.New("reteval: scope differs from manifest")
	case hash != m.GoldHash:
		return nil, "", errors.New("reteval: gold differs from manifest")
	}
	rows, err := m.index()
	if err != nil {
		return nil, "", err
	}
	matched := 0
	for _, q := range set.Questions {
		if row, exists := rows[q.ID]; exists {
			matched++
			if row.Question != "" && (row.Question != q.Question || row.Domain != q.Domain) {
				return nil, "", fmt.Errorf("reteval: manifest question or domain differs from gold for row %q", q.ID)
			}
			if len(row.ItemStarts) != len(q.AnswerItems) {
				return nil, "", fmt.Errorf("reteval: invalid manifest items for %q", q.ID)
			}
			n := len(q.Gold)
			for i, item := range q.AnswerItems {
				if row.ItemStarts[i] != n {
					return nil, "", fmt.Errorf("reteval: invalid manifest item size for %q", q.ID)
				}
				n += len(item.Evidence)
			}
			if len(row.Anchors) != n {
				return nil, "", fmt.Errorf("reteval: invalid manifest anchors for %q", q.ID)
			}
		}
	}
	if matched != len(rows) {
		return nil, "", errors.New("reteval: manifest includes unknown question ids")
	}
	digest, err := contentHash(m)
	return rows, digest, err
}
