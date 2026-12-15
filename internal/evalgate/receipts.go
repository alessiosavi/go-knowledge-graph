package evalgate

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"
	"slices"
	"strings"
	"time"
)

const (
	baseArm      = "base"
	candidateArm = "candidate"
)

var gateArms = [...]string{baseArm, candidateArm}

// Receipt is the terminal record of one runner invocation. The runner writes
// receipts/<invocation_id>.json and outputs/<invocation_id>.jsonl.
type Receipt struct {
	Version              int     `json:"version"`
	RunID                string  `json:"run_id"`
	Arm                  string  `json:"arm"`
	Set                  string  `json:"set"`
	Repeat               int     `json:"repeat"`
	Attempt              int     `json:"attempt"`
	ImageID              string  `json:"image_id"`
	GitSHA               string  `json:"git_sha"`
	EnvSHA256            string  `json:"env_sha256"`
	RenderedConfigSHA256 string  `json:"rendered_config_sha256,omitempty"`
	VocabularySHA256     string  `json:"vocabulary_sha256,omitempty"`
	QuestionsSHA256      string  `json:"questions_sha256"`
	OutputSHA256         string  `json:"output_sha256"`
	ExitStatus           int     `json:"exit_status"`
	RowsWritten          int     `json:"rows_written"`
	TruncatedBytes       int64   `json:"truncated_bytes"`
	SettledUSD           float64 `json:"settled_usd"`
	Ledger               string  `json:"ledger"`
	InvocationID         string  `json:"invocation_id"`
	StartedAt            string  `json:"started_at"`
	EndedAt              string  `json:"ended_at"`
}

type receiptSlot struct {
	arm, set string
	repeat   int
}

func (r Receipt) slot() receiptSlot { return receiptSlot{r.Arm, r.Set, r.Repeat} }

func (s receiptSlot) reason(message string) Reason {
	return Reason{Rule: "validation", Arm: s.arm, Set: s.set, Repeat: &s.repeat, Message: message}
}

func readReceipts(root *os.Root) ([]Receipt, string, []Reason) {
	dir, err := root.Open("receipts")
	if err != nil {
		return nil, "", []Reason{{Rule: "validation", Message: "cannot open receipts directory"}}
	}
	defer dir.Close()
	entries, err := dir.ReadDir(-1)
	if err != nil {
		return nil, "", []Reason{{Rule: "validation", Message: "cannot list receipts directory"}}
	}
	slices.SortFunc(entries, func(a, b os.DirEntry) int { return strings.Compare(a.Name(), b.Name()) })
	receipts := make([]Receipt, 0, len(entries))
	var reasons []Reason
	for _, entry := range entries {
		if path.Ext(entry.Name()) != ".json" {
			continue
		}
		raw, err := root.ReadFile(path.Join("receipts", entry.Name()))
		receipt, invalid := decodeReceipt(raw)
		if err != nil || invalid != nil || entry.Name() != receipt.InvocationID+".json" {
			message := "invalid receipt or invocation filename"
			if invalid != nil && err == nil {
				message = invalid.Error()
			}
			reasons = append(reasons, Reason{Rule: "validation", Message: message})
			continue
		}
		receipts = append(receipts, receipt)
	}
	canonical, _ := json.Marshal(receipts)
	return receipts, sha256Hex(canonical), reasons
}

func decodeReceipt(raw []byte) (Receipt, error) {
	var r Receipt
	wire := struct {
		*Receipt
		ExitStatus     *int     `json:"exit_status"`
		RowsWritten    *int     `json:"rows_written"`
		TruncatedBytes *int64   `json:"truncated_bytes"`
		SettledUSD     *float64 `json:"settled_usd"`
	}{Receipt: &r}
	if json.Unmarshal(raw, &wire) != nil || wire.ExitStatus == nil || wire.RowsWritten == nil ||
		wire.TruncatedBytes == nil || wire.SettledUSD == nil {
		return Receipt{}, errors.New("receipt requires v1 terminal fields including exit status, row count, truncation and settled spend")
	}
	r.ExitStatus, r.RowsWritten, r.TruncatedBytes, r.SettledUSD = *wire.ExitStatus, *wire.RowsWritten, *wire.TruncatedBytes, *wire.SettledUSD
	start, startErr := time.Parse(time.RFC3339, r.StartedAt)
	end, endErr := time.Parse(time.RFC3339, r.EndedAt)
	if r.Version != 1 || r.RunID == "" || (r.Arm != baseArm && r.Arm != candidateArm) ||
		r.Set == "" || r.Repeat < 1 || r.Attempt < 1 || !gateFilePath(r.InvocationID) || path.Base(r.InvocationID) != r.InvocationID ||
		strings.TrimSpace(r.ImageID) == "" || !validHex(r.GitSHA, 40) || !validSHA256(r.EnvSHA256) ||
		(r.RenderedConfigSHA256 != "" && !validSHA256(r.RenderedConfigSHA256)) ||
		(r.VocabularySHA256 != "" && !validSHA256(r.VocabularySHA256)) ||
		!validSHA256(r.QuestionsSHA256) || (r.ExitStatus == 0 || r.OutputSHA256 != "") && !validSHA256(r.OutputSHA256) ||
		r.RowsWritten < 0 || r.TruncatedBytes < 0 || r.SettledUSD < 0 || strings.TrimSpace(r.Ledger) == "" ||
		startErr != nil || endErr != nil || end.Before(start) {
		return Receipt{}, errors.New("invalid v1 receipt identity, digests or terminal evidence")
	}
	return r, nil
}

func receiptOutput(root *os.Root, receipt Receipt) ([]byte, error) {
	raw, err := root.ReadFile(path.Join("outputs", receipt.InvocationID+".jsonl"))
	if err != nil {
		return nil, errors.New("cannot read invocation output")
	}
	if sha256Hex(raw) != receipt.OutputSHA256 {
		return nil, errors.New("output hash differs from receipt")
	}
	return raw, nil
}

func readInvocation(root *os.Root, receipt Receipt, questions map[string]frozenQuestion) (Invocation, string, error) {
	raw, err := receiptOutput(root, receipt)
	if err != nil {
		return Invocation{}, "", err
	}
	invocation := Invocation{Set: receipt.Set, Repeat: receipt.Repeat, SettledUSD: receipt.SettledUSD}
	seen := make(map[string]bool, len(questions))
	var settingsHash string
	err = readJSONLines(bytes.NewReader(raw), func(raw []byte) error {
		row, err := DecodeRow(raw)
		if err != nil {
			return err
		}
		if _, ok := questions[row.ID]; !ok || seen[row.ID] {
			return errors.New("unexpected or duplicate output row")
		}
		if row.Arm != receipt.Arm || row.SnapshotID != receipt.RunID || row.Manifest != receipt.QuestionsSHA256 {
			return errors.New("output row bindings do not match receipt")
		}
		if !validSHA256(row.SettingsHash) || settingsHash != "" && row.SettingsHash != settingsHash {
			return errors.New("missing or mixed settings hash within invocation")
		}
		settingsHash = row.SettingsHash
		seen[row.ID] = true
		invocation.Rows = append(invocation.Rows, row)
		return nil
	})
	if err != nil {
		return Invocation{}, "", err
	}
	if len(seen) != len(questions) {
		return Invocation{}, "", errors.New("missing output row")
	}
	if len(seen) != receipt.RowsWritten {
		return Invocation{}, "", fmt.Errorf("receipt row count %d differs from output count %d", receipt.RowsWritten, len(seen))
	}
	return invocation, settingsHash, nil
}
