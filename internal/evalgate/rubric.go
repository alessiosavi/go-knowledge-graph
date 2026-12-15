package evalgate

import (
	"encoding/json"
	"errors"
	"io"
	"strings"
)

type Rubric struct {
	Set      string `json:"set"`
	RowID    string `json:"row_id"`
	RubricID string `json:"rubric_id"`
	Text     string `json:"text"`
	Absolute bool   `json:"absolute"`
}

type RubricKey struct {
	Set           string `json:"set"`
	RowID         string `json:"row_id"`
	Repeat        int    `json:"repeat"`
	Arm           string `json:"arm"`
	OutputSHA256  string `json:"output_sha256"`
	HistorySHA256 string `json:"history_sha256,omitempty"`
	RubricID      string `json:"rubric_id"`
}

type RubricLabel struct {
	RubricKey
	Verdict string `json:"verdict"`
	By      string `json:"by"`
	At      string `json:"at"`
}

// LoadRubrics reads the rubric definitions pinned by the manifest.
func LoadRubrics(r io.Reader) ([]Rubric, error) {
	var rubrics []Rubric
	seen := make(map[[3]string]bool)
	err := readJSONLines(r, func(raw []byte) error {
		var rubric Rubric
		wire := struct {
			*Rubric
			Absolute *bool `json:"absolute"`
		}{Rubric: &rubric}
		if err := json.Unmarshal(raw, &wire); err != nil {
			return errors.New("invalid rubric JSON or field type")
		}
		if wire.Absolute == nil {
			return errors.New("rubric requires a boolean absolute field")
		}
		rubric.Absolute = *wire.Absolute
		if rubric.Set == "" || rubric.RowID == "" || rubric.RubricID == "" || strings.TrimSpace(rubric.Text) == "" {
			return errors.New("rubric requires set, row_id, rubric_id and text")
		}
		key := [3]string{rubric.Set, rubric.RowID, rubric.RubricID}
		if seen[key] {
			return errors.New("duplicate rubric")
		}
		seen[key] = true
		rubrics = append(rubrics, rubric)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return rubrics, nil
}

// Key binds a resolved label to the raw reply and verified request history.
func (r Rubric) Key(row Row, repeat int) RubricKey {
	key := RubricKey{Set: r.Set, RowID: r.RowID, Repeat: repeat, Arm: row.Arm,
		OutputSHA256: sha256Hex([]byte(row.PreCleaningReply)), RubricID: r.RubricID}
	if len(row.history) > 0 {
		raw, _ := json.Marshal(row.history)
		key.HistorySHA256 = sha256Hex(raw)
	}
	return key
}

func (key RubricKey) valid() bool {
	return key.Repeat >= 0 && (key.Arm == "base" || key.Arm == "candidate") && validSHA256(key.OutputSHA256) &&
		(key.HistorySHA256 == "" || validSHA256(key.HistorySHA256))
}

func rubricVerdict(v string) bool { return v == "pass" || v == "fail" || v == "unsure" }
