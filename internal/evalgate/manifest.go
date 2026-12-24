package evalgate

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

const defaultRepeats = 3

// LoadManifest reads the v1 manifest and validates its file references.
func LoadManifest(path string) (Manifest, error) {
	var wire struct {
		Manifest
		Labels string `json:"labels"`
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return Manifest{}, errors.New("cannot read manifest")
	}
	if err := json.Unmarshal(raw, &wire); err != nil {
		return Manifest{}, errors.New("invalid manifest JSON or field type")
	}
	m := wire.Manifest
	m.Labels = wire.Labels
	if m.Version != 1 || strings.TrimSpace(m.Domain) == "" || (m.Kind != "regression" && m.Kind != "promotion") {
		return Manifest{}, errors.New("manifest requires version 1, a domain, and kind regression or promotion")
	}
	for _, n := range []json.Number{m.Thresholds.T1, m.Thresholds.T2, m.Thresholds.Floor} {
		if n == "" || decimalRat(n) == nil {
			return Manifest{}, errors.New("invalid or missing manifest threshold")
		}
	}
	if !gateFilePath(m.Labels) {
		return Manifest{}, errors.New("manifest requires a relative labels file")
	}
	for path, digest := range m.Files {
		if !gateFilePath(path) || path == m.Labels || !validSHA256(digest) {
			return Manifest{}, errors.New("manifest files require relative paths, SHA-256 digests, and exclusion of labels")
		}
	}
	if m.Files[m.Gold] == "" || m.Files[m.Rubrics] == "" {
		return Manifest{}, errors.New("manifest must pin both gold and rubrics files")
	}
	seen := make(map[string]bool)
	for i, set := range m.Sets {
		if strings.TrimSpace(set.Name) == "" || seen[set.Name] || set.Kind != "fixed" || m.Files[set.File] == "" || set.Repeats < 0 {
			return Manifest{}, errors.New("manifest requires unique named fixed sets with pinned question files and valid repeats")
		}
		seen[set.Name] = true
		if set.Repeats == 0 {
			m.Sets[i].Repeats = defaultRepeats
		}
	}
	if !seen[normalSet] {
		return Manifest{}, errors.New("manifest requires the normal control set")
	}
	return m, nil
}

func gateFilePath(path string) bool {
	return path != "." && fs.ValidPath(path) && filepath.IsLocal(path) && !strings.Contains(path, "\\")
}

type frozenQuestion struct {
	ID           string          `json:"id"`
	Domain       string          `json:"domain"`
	Input        string          `json:"input"`
	Instructions string          `json:"instructions,omitempty"`
	Context      json.RawMessage `json:"context,omitempty"`

	chainID string
	route   string
	turn    int
}

type gateInputs struct {
	Manifest
	questions map[string]map[string]frozenQuestion
	gold      map[string]Gold
	rubrics   []Rubric
}

func readGateInputs(path string, m Manifest) (gateInputs, error) {
	root, err := os.OpenRoot(filepath.Dir(path))
	if err != nil {
		return gateInputs{}, errors.New("cannot open manifest directory")
	}
	defer root.Close()

	files := make(map[string][]byte, len(m.Files))
	for _, name := range slices.Sorted(maps.Keys(m.Files)) {
		raw, err := root.ReadFile(name)
		if err != nil {
			return gateInputs{}, fmt.Errorf("cannot read pinned manifest file %q", name)
		}
		if sha256Hex(raw) != m.Files[name] {
			return gateInputs{}, fmt.Errorf("manifest file hash mismatch for %q", name)
		}
		files[name] = raw
	}
	input := gateInputs{Manifest: m, questions: make(map[string]map[string]frozenQuestion)}
	input.gold, err = LoadGold(bytes.NewReader(files[m.Gold]))
	if err != nil {
		return gateInputs{}, fmt.Errorf("gold: %w", err)
	}
	input.rubrics, err = LoadRubrics(bytes.NewReader(files[m.Rubrics]))
	if err != nil {
		return gateInputs{}, fmt.Errorf("rubrics: %w", err)
	}
	for _, set := range m.Sets {
		questions := make(map[string]frozenQuestion)
		ids := make(map[string]bool)
		err := readJSONLines(bytes.NewReader(files[set.File]), func(raw []byte) error {
			var q frozenQuestion
			if err := json.Unmarshal(raw, &q); err != nil {
				return fmt.Errorf("invalid question: %w", err)
			}
			turns, routes, err := ReadQuestionTurns(raw)
			if err != nil {
				return fmt.Errorf("invalid question: %w", err)
			}
			if strings.TrimSpace(q.ID) == "" {
				return errors.New("question needs a valid JSON record with a nonempty id")
			}
			if q.Domain != m.Domain {
				return errors.New("question domain differs from manifest")
			}
			if ids[q.ID] {
				return errors.New("duplicate question id")
			}
			ids[q.ID] = true
			add := func(question frozenQuestion) error {
				if _, duplicate := questions[question.ID]; duplicate {
					return fmt.Errorf("duplicate question output id %q", question.ID)
				}
				questions[question.ID] = question
				return nil
			}
			if len(turns) == 0 {
				return add(q)
			}
			if _, err := ReadChainQuestionFields(raw); err != nil {
				return fmt.Errorf("invalid question: %w", err)
			}
			for i, text := range turns {
				turn := q
				turn.ID, turn.Input = TurnID(q.ID, i+1), text
				turn.chainID, turn.turn = q.ID, i+1
				turn.route = ResponsesRoute
				if len(routes) != 0 {
					turn.route = routes[i]
				}
				if err := add(turn); err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil {
			return gateInputs{}, fmt.Errorf("questions in set %q: %w", set.Name, err)
		}
		if len(questions) == 0 {
			return gateInputs{}, fmt.Errorf("no questions in set %q", set.Name)
		}
		input.questions[set.Name] = questions
	}
	if m.Kind == "promotion" && !input.hasAbsoluteCheck() {
		return gateInputs{}, errors.New("promotion manifest requires an absolute gold row or rubric in the frozen matrix")
	}
	return input, nil
}

func (g gateInputs) hasAbsoluteCheck() bool {
	for _, rubric := range g.rubrics {
		if _, exists := g.questions[rubric.Set][rubric.RowID]; exists && rubric.Absolute {
			return true
		}
	}
	for _, questions := range g.questions {
		for id := range questions {
			if g.gold[id].Absolute {
				return true
			}
		}
	}
	return false
}

func readLabelRevision(manifestPath string, m Manifest) ([]byte, error) {
	root, err := os.OpenRoot(filepath.Dir(manifestPath))
	if err != nil {
		return nil, errors.New("cannot open manifest directory")
	}
	defer root.Close()
	raw, err := root.ReadFile(m.Labels)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, errors.New("cannot read label revision")
	}
	return raw, nil
}
