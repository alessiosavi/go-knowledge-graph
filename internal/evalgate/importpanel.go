package evalgate

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"
)

// CalibrationProvenance identifies the archived source and exact panel rows.
type CalibrationProvenance struct {
	Source       string      `json:"source"`
	BaseSHA      string      `json:"base_sha"`
	CandidateSHA string      `json:"candidate_sha"`
	PanelSHA256  string      `json:"panel_sha256"`
	Matrix       []PanelSlot `json:"matrix"`
}

type PanelSlot struct {
	Set    string   `json:"set"`
	Repeat int      `json:"repeat"`
	RowIDs []string `json:"row_ids"`
}

type panelInvocation struct {
	Set        string  `json:"set"`
	Repeat     int     `json:"repeat"`
	SettledUSD float64 `json:"settled_usd"`
	Rows       []struct {
		Row
		Error *bool `json:"error"`
	} `json:"rows"`
}

// ImportPanel scores pre-decoded archived data. Live artifact provenance
// cannot be recovered from a panel, so its status is always CALIBRATION.
func ImportPanel(path string) (Verdict, Meta, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return Verdict{}, Meta{}, errors.New("cannot read calibration panel")
	}
	var panel struct {
		Version    int                   `json:"version"`
		Provenance CalibrationProvenance `json:"provenance"`
		Thresholds Thresholds            `json:"thresholds"`
		Base       []panelInvocation     `json:"base"`
		Candidate  []panelInvocation     `json:"candidate"`
		Labels     []json.RawMessage     `json:"labels"`
		Gold       []json.RawMessage     `json:"gold"`
		Rubrics    []json.RawMessage     `json:"rubrics"`
	}
	if json.Unmarshal(raw, &panel) != nil || panel.Version != 1 || strings.TrimSpace(panel.Provenance.Source) == "" ||
		strings.TrimSpace(panel.Provenance.BaseSHA) == "" || strings.TrimSpace(panel.Provenance.CandidateSHA) == "" {
		return Verdict{}, Meta{}, errors.New("panel requires v1 JSON with source, base_sha and candidate_sha")
	}
	inputs := gateInputs{Manifest: Manifest{Kind: "regression", Thresholds: panel.Thresholds}}
	for _, n := range []json.Number{panel.Thresholds.T1, panel.Thresholds.T2, panel.Thresholds.Floor} {
		if n == "" || decimalRat(n) == nil {
			return Verdict{}, Meta{}, errors.New("invalid or missing calibration threshold")
		}
	}
	labelRevision := panelJSONLines(panel.Labels)
	labels, err := LoadLabels(bytes.NewReader(labelRevision))
	if err != nil {
		return Verdict{}, Meta{}, fmt.Errorf("panel labels: %w", err)
	}
	inputs.gold, err = LoadGold(bytes.NewReader(panelJSONLines(panel.Gold)))
	if err != nil {
		return Verdict{}, Meta{}, fmt.Errorf("panel gold: %w", err)
	}
	inputs.rubrics, err = LoadRubrics(bytes.NewReader(panelJSONLines(panel.Rubrics)))
	if err != nil {
		return Verdict{}, Meta{}, fmt.Errorf("panel rubrics: %w", err)
	}
	base, baseMatrix, err := unpackPanel(baseArm, panel.Base)
	if err != nil {
		return Verdict{}, Meta{}, err
	}
	candidate, candidateMatrix, err := unpackPanel(candidateArm, panel.Candidate)
	if err != nil {
		return Verdict{}, Meta{}, err
	}
	if !maps.EqualFunc(baseMatrix, candidateMatrix, slices.Equal[[]string, string]) {
		return Verdict{}, Meta{}, errors.New("calibration panel arms have different set, repeat or row IDs")
	}
	panel.Provenance.PanelSHA256 = sha256Hex(raw)
	panel.Provenance.Matrix = nil
	for _, slot := range slices.SortedFunc(maps.Keys(baseMatrix), func(a, b receiptSlot) int {
		if order := strings.Compare(a.set, b.set); order != 0 {
			return order
		}
		return a.repeat - b.repeat
	}) {
		panel.Provenance.Matrix = append(panel.Provenance.Matrix, PanelSlot{slot.set, slot.repeat, baseMatrix[slot]})
	}
	verdict := compare(base, candidate, labels, inputs)
	verdict.RuleOutcomes = calibrationRules(verdict)
	verdict.Status = Calibration
	meta := Meta{Calibration: &panel.Provenance, LabelRevisionDigest: sha256Hex(labelRevision)}
	return verdict, meta, nil
}

func panelJSONLines(rows []json.RawMessage) []byte {
	var output, compact bytes.Buffer
	for _, row := range rows {
		compact.Reset()
		// The panel JSON decoder has already validated each value.
		_ = json.Compact(&compact, row)
		output.Write(compact.Bytes())
		output.WriteByte('\n')
	}
	return output.Bytes()
}

func unpackPanel(arm string, raw []panelInvocation) ([]Invocation, map[receiptSlot][]string, error) {
	if len(raw) == 0 {
		return nil, nil, fmt.Errorf("calibration panel requires %s rows", arm)
	}
	invocations := make([]Invocation, 0, len(raw))
	matrix := make(map[receiptSlot][]string, len(raw))
	for _, p := range raw {
		slot := receiptSlot{set: p.Set, repeat: p.Repeat}
		if strings.TrimSpace(p.Set) == "" || p.Repeat < 1 || len(p.Rows) == 0 || matrix[slot] != nil {
			return nil, nil, fmt.Errorf("invalid or duplicate calibration set and repeat in %s", arm)
		}
		inv := Invocation{Set: p.Set, Repeat: p.Repeat, SettledUSD: p.SettledUSD}
		ids := make(map[string]bool)
		for _, record := range p.Rows {
			row := record.Row
			if strings.TrimSpace(row.ID) == "" || ids[row.ID] || row.Arm != arm || record.Error == nil {
				return nil, nil, fmt.Errorf("invalid or duplicate pre-decoded calibration row in %s", arm)
			}
			ids[row.ID] = true
			row.Error = *record.Error
			inv.Rows = append(inv.Rows, row)
		}
		matrix[slot] = slices.Sorted(maps.Keys(ids))
		invocations = append(invocations, inv)
	}
	return invocations, matrix, nil
}

func calibrationRules(verdict Verdict) []RuleOutcome {
	outcomes := make([]RuleOutcome, 0, 7)
	for r := 'a'; r <= 'g'; r++ {
		rule, status := string(r), "not evaluated"
		if verdict.Status == Pass || verdict.Status == Fail {
			status = "pass"
			if slices.ContainsFunc(verdict.Reasons, func(reason Reason) bool { return reason.Rule == rule }) {
				status = "fail"
			}
		}
		outcomes = append(outcomes, RuleOutcome{Rule: rule, Status: status})
	}
	return outcomes
}
