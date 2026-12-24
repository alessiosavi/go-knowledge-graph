package evalgate

import (
	"bufio"
	"bytes"
	"cmp"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/alessiosavi/go-knowledge-graph/internal/conversation"
	"github.com/alessiosavi/go-knowledge-graph/internal/llmusage"
)

type CardKey struct {
	Set       string `json:"set"`
	RowID     string `json:"row_id"`
	ProductID string `json:"product_id"`
}

type CardLabel struct {
	CardKey
	Verdict string `json:"verdict"`
	By      string `json:"by"`
	At      string `json:"at"`
}

type Labels struct {
	Cards   map[CardKey]CardLabel
	Rubrics map[RubricKey]RubricLabel
}

// LoadLabels reads the resolved label revision. Each key has one verdict.
// Resolution of independent judges' votes is upstream of the scorer.
func LoadLabels(r io.Reader) (Labels, error) {
	labels := Labels{Cards: make(map[CardKey]CardLabel), Rubrics: make(map[RubricKey]RubricLabel)}
	err := readJSONLines(r, func(raw []byte) error {
		var label struct {
			RubricLabel
			ProductID string `json:"product_id"`
			Repeat    *int   `json:"repeat"`
		}
		if err := json.Unmarshal(raw, &label); err != nil {
			return errors.New("invalid label JSON or field type")
		}
		if label.Set == "" || label.RowID == "" || label.By == "" || label.At == "" {
			return errors.New("label requires set, row_id, by and at")
		}
		if label.RubricID != "" {
			if label.ProductID != "" || label.Repeat == nil || !rubricVerdict(label.Verdict) {
				return errors.New("invalid rubric label")
			}
			label.RubricKey.Repeat = *label.Repeat
			if !label.RubricKey.valid() {
				return errors.New("invalid rubric label")
			}
			if _, ok := labels.Rubrics[label.RubricKey]; ok {
				return errors.New("duplicate rubric label")
			}
			labels.Rubrics[label.RubricKey] = label.RubricLabel
			return nil
		}
		if label.ProductID == "" || label.Arm != "" || label.Repeat != nil || label.OutputSHA256 != "" || label.HistorySHA256 != "" || !cardVerdict(label.Verdict) {
			return errors.New("invalid card label")
		}
		key := CardKey{Set: label.Set, RowID: label.RowID, ProductID: label.ProductID}
		if _, ok := labels.Cards[key]; ok {
			return errors.New("duplicate card label")
		}
		labels.Cards[key] = CardLabel{CardKey: key, Verdict: label.Verdict, By: label.By, At: label.At}
		return nil
	})
	if err != nil {
		return Labels{}, err
	}
	return labels, nil
}

func cardVerdict(v string) bool { return v == "right" || v == "wrong" || v == "unsure" }

func readJSONLines(r io.Reader, visit func([]byte) error) error {
	reader := bufio.NewReader(r)
	for line := 1; ; line++ {
		raw, err := reader.ReadBytes('\n')
		if err != nil && err != io.EOF {
			return fmt.Errorf("line %d: %w", line, err)
		}
		if raw = bytes.TrimSpace(raw); len(raw) != 0 {
			if invalid := visit(raw); invalid != nil {
				return fmt.Errorf("line %d: %w", line, invalid)
			}
		}
		if err == io.EOF {
			return nil
		}
	}
}

func validSHA256(s string) bool {
	return validHex(s, 64)
}

func validHex(s string, length int) bool {
	if len(s) != length {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil
}

type judgeItem struct {
	ID           string                     `json:"id"`
	Kind         string                     `json:"kind"`
	Input        string                     `json:"input"`
	Instructions string                     `json:"instructions,omitempty"`
	Context      json.RawMessage            `json:"context,omitempty"`
	Product      *Card                      `json:"product,omitempty"`
	Rubric       string                     `json:"rubric,omitempty"`
	Answer       *string                    `json:"answer,omitempty"`
	Products     []Card                     `json:"products,omitempty"`
	Alternatives []Card                     `json:"alternatives,omitempty"`
	Passages     []Passage                  `json:"passages,omitempty"`
	History      []conversation.HistoryTurn `json:"history,omitempty"`

	cardKey    *CardKey
	rubricKeys []RubricKey
}

// ExportLabels emits only unresolved items, ordered by opaque ID independently
// of their arm, repeat and order of execution.
func ExportLabels(manifestPath, runDir string, out io.Writer) error {
	g, items, err := blindItems(manifestPath, runDir)
	if err != nil {
		return err
	}
	raw, err := readLabelRevision(manifestPath, g.inputs.Manifest)
	if err != nil {
		return err
	}
	labels, err := LoadLabels(bytes.NewReader(raw))
	if err != nil {
		return err
	}
	enc := json.NewEncoder(out)
	for _, id := range slices.Sorted(maps.Keys(items)) {
		item := items[id]
		unresolved := false
		if item.cardKey != nil {
			verdict := labels.Cards[*item.cardKey].Verdict
			unresolved = verdict == "" || verdict == "unsure"
		} else {
			unresolved = slices.ContainsFunc(item.rubricKeys, func(key RubricKey) bool {
				verdict := labels.Rubrics[key].Verdict
				return verdict == "" || verdict == "unsure"
			})
		}
		if unresolved {
			if err := enc.Encode(item); err != nil {
				return err
			}
		}
	}
	return nil
}

// ResolveBlindLabels maps an adjudicated file of {id,verdict,by,at} back
// to the original run. An identical display can cover several rubric keys.
func ResolveBlindLabels(manifestPath, runDir string, in io.Reader) (Labels, error) {
	_, items, err := blindItems(manifestPath, runDir)
	if err != nil {
		return Labels{}, err
	}
	labels := Labels{Cards: make(map[CardKey]CardLabel), Rubrics: make(map[RubricKey]RubricLabel)}
	seen := make(map[string]bool)
	err = readJSONLines(in, func(raw []byte) error {
		var vote struct {
			ID      string `json:"id"`
			Verdict string `json:"verdict"`
			By      string `json:"by"`
			At      string `json:"at"`
		}
		if json.Unmarshal(raw, &vote) != nil || strings.TrimSpace(vote.By) == "" || strings.TrimSpace(vote.At) == "" {
			return errors.New("invalid blind vote or missing by and at")
		}
		item, ok := items[vote.ID]
		if !ok || seen[vote.ID] {
			return errors.New("unknown or duplicate blind item ID")
		}
		seen[vote.ID] = true
		if item.cardKey != nil {
			if !cardVerdict(vote.Verdict) {
				return errors.New("invalid blind card verdict")
			}
			key := *item.cardKey
			labels.Cards[key] = CardLabel{CardKey: key, Verdict: vote.Verdict, By: vote.By, At: vote.At}
			return nil
		}
		if !rubricVerdict(vote.Verdict) {
			return errors.New("invalid blind rubric verdict")
		}
		for _, key := range item.rubricKeys {
			if previous, ok := labels.Rubrics[key]; ok && previous.Verdict != vote.Verdict {
				return errors.New("conflicting verdicts for the same rubric label key")
			}
			labels.Rubrics[key] = RubricLabel{RubricKey: key, Verdict: vote.Verdict, By: vote.By, At: vote.At}
		}
		return nil
	})
	return labels, err
}

func blindItems(manifestPath, runDir string) (gateRun, map[string]*judgeItem, error) {
	g := loadGateRun(manifestPath, runDir)
	if len(g.issues) != 0 {
		return g, nil, fmt.Errorf("run is INCOMPLETE: %s", g.issues[0].Message)
	}
	rubrics := make(map[rowKey][]Rubric)
	for _, rubric := range g.inputs.rubrics {
		key := rowKey{rubric.Set, rubric.RowID}
		rubrics[key] = append(rubrics[key], rubric)
	}
	items := make(map[string]*judgeItem)
	for _, arm := range gateArms {
		for _, inv := range g.invocations[arm] {
			for _, row := range inv.Rows {
				q := g.inputs.questions[inv.Set][row.ID]
				item := judgeItem{Input: q.Input, Context: q.Context, Instructions: q.Instructions}
				for _, cards := range [][]Card{row.Response.Products, row.Response.Alternatives, row.unscoredCards} {
					for _, card := range cards {
						key := CardKey{Set: inv.Set, RowID: row.ID, ProductID: card.ProductID}
						id := blindID(g.meta.ReceiptSetDigest, key)
						existing := items[id]
						if existing == nil || card.Title < existing.Product.Title {
							input := item
							input.ID, input.Kind, input.cardKey = id, "card", &key
							input.Product = &Card{ProductID: card.ProductID, Title: card.Title}
							items[id] = &input
						}
					}
				}
				for _, rubric := range rubrics[rowKey{inv.Set, row.ID}] {
					if row.Error {
						continue
					}
					key := rubric.Key(row, inv.Repeat)
					input := item
					input.Kind, input.Rubric, input.Answer = "rubric", rubric.Text, &row.Response.OutputText
					input.Products, input.Alternatives, input.Passages = row.Response.Products, row.Response.Alternatives, row.Response.Passages
					input.History = row.history
					id := blindID(g.meta.ReceiptSetDigest, struct {
						Set, RowID, RubricID, OutputSHA256 string
						Input                              judgeItem
					}{key.Set, key.RowID, key.RubricID, key.OutputSHA256, input})
					if existing := items[id]; existing != nil {
						existing.rubricKeys = append(existing.rubricKeys, key)
					} else {
						input.ID, input.rubricKeys = id, []RubricKey{key}
						items[id] = &input
					}
				}
			}
		}
	}
	return g, items, nil
}

func blindID(receipts string, key any) string {
	raw, _ := json.Marshal(key)
	return sha256Hex(append([]byte(receipts), raw...))
}

// WriteLabels serializes the resolved labels as canonical, ordered JSONL.
func WriteLabels(out io.Writer, labels Labels) error {
	enc := json.NewEncoder(out)
	for _, key := range slices.SortedFunc(maps.Keys(labels.Cards), compareCardKeys) {
		if err := enc.Encode(labels.Cards[key]); err != nil {
			return err
		}
	}
	for _, key := range slices.SortedFunc(maps.Keys(labels.Rubrics), compareRubricKeys) {
		if err := enc.Encode(labels.Rubrics[key]); err != nil {
			return err
		}
	}
	return nil
}

func compareCardKeys(a, b CardKey) int {
	return cmp.Or(cmp.Compare(a.Set, b.Set), cmp.Compare(a.RowID, b.RowID), cmp.Compare(a.ProductID, b.ProductID))
}

func compareRubricKeys(a, b RubricKey) int {
	return cmp.Or(cmp.Compare(a.Set, b.Set), cmp.Compare(a.RowID, b.RowID), cmp.Compare(a.Repeat, b.Repeat),
		cmp.Compare(a.Arm, b.Arm), cmp.Compare(a.OutputSHA256, b.OutputSHA256), cmp.Compare(a.HistorySHA256, b.HistorySHA256), cmp.Compare(a.RubricID, b.RubricID))
}

// InstallLabels merges resolved labels into the manifest's mutable revision.
// A single writer holds the lock from reading through publishing the revision.
func InstallLabels(manifestPath string, incoming Labels) error {
	m, err := LoadManifest(manifestPath)
	if err != nil {
		return err
	}
	root, err := os.OpenRoot(filepath.Dir(manifestPath))
	if err != nil {
		return err
	}
	defer root.Close()
	lock, err := lockGateDirectory(root)
	if err != nil {
		return fmt.Errorf("lock label revision: %w", err)
	}
	defer lock.Close()
	raw, err := root.ReadFile(m.Labels)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("read label revision: %w", err)
	}
	labels, err := LoadLabels(bytes.NewReader(raw))
	if err != nil {
		return err
	}
	maps.Copy(labels.Cards, incoming.Cards)
	maps.Copy(labels.Rubrics, incoming.Rubrics)
	var data bytes.Buffer
	if err := WriteLabels(&data, labels); err != nil {
		return err
	}
	return publishGateFile(root, m.Labels, data.Bytes())
}

func lockGateDirectory(root *os.Root) (*os.File, error) {
	dir, err := root.Open(".")
	if err != nil {
		return nil, err
	}
	if err := llmusage.LockOutput(dir); err != nil {
		dir.Close()
		return nil, err
	}
	return dir, nil
}

func publishGateFile(root *os.Root, name string, raw []byte) error {
	temp := filepath.Join(filepath.Dir(name), ".eval-gate-"+rand.Text())
	f, err := root.OpenFile(temp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	defer root.Remove(temp)
	_, writeErr := f.Write(raw)
	if writeErr == nil {
		writeErr = f.Sync()
	}
	closeErr := f.Close()
	if err := errors.Join(writeErr, closeErr); err != nil {
		return err
	}
	return root.Rename(temp, name)
}
