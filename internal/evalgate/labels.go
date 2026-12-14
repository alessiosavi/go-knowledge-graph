package evalgate

import (
	"bufio"
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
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
		if label.ProductID == "" || label.Arm != "" || label.Repeat != nil || label.OutputSHA256 != "" || !cardVerdict(label.Verdict) {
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
