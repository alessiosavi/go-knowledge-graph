package evalgate

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"os"
	"path"
	"slices"
	"strings"
	"time"
)

const (
	baseArm              = "base"
	candidateArm         = "candidate"
	ledgerStopExitStatus = 4 // eval-agent receipt contract
)

var gateArms = [...]string{baseArm, candidateArm}

// Receipt is the terminal record of one runner invocation. The runner writes
// receipts/<invocation_id>.json and outputs/<invocation_id>.jsonl.
type Receipt struct {
	Version              int         `json:"version"`
	RunID                string      `json:"run_id"`
	Arm                  string      `json:"arm"`
	Set                  string      `json:"set"`
	Repeat               int         `json:"repeat"`
	Attempt              int         `json:"attempt"`
	ImageID              string      `json:"image_id"`
	GitSHA               string      `json:"git_sha"`
	EnvSHA256            string      `json:"env_sha256"`
	RenderedConfigSHA256 string      `json:"rendered_config_sha256,omitempty"`
	VocabularySHA256     string      `json:"vocabulary_sha256,omitempty"`
	QuestionsSHA256      string      `json:"questions_sha256"`
	OutputSHA256         string      `json:"output_sha256"`
	ExitStatus           int         `json:"exit_status"`
	RowsWritten          int         `json:"rows_written"`
	TruncatedBytes       int64       `json:"truncated_bytes"`
	SettledUSD           json.Number `json:"settled_usd"`
	Ledger               string      `json:"ledger"`
	InvocationID         string      `json:"invocation_id"`
	HistoryProfile       string      `json:"history_profile,omitempty"`
	StartedAt            string      `json:"started_at"`
	EndedAt              string      `json:"ended_at"`

	startedAt, endedAt time.Time
	settledUSD         *big.Rat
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
		name := entry.Name()
		raw, err := root.ReadFile(path.Join("receipts", name))
		receipt, invalid := decodeReceipt(raw)
		if err != nil || invalid != nil || name != receipt.InvocationID+".json" {
			var message string
			switch {
			case err != nil:
				message = fmt.Sprintf("receipt %s: cannot read: %v", name, err)
			case invalid != nil:
				message = fmt.Sprintf("receipt %s: %v", name, invalid)
			default:
				message = fmt.Sprintf("receipt %s: file name does not match invocation_id %q", name, receipt.InvocationID)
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
		ExitStatus     *int            `json:"exit_status"`
		RowsWritten    *int            `json:"rows_written"`
		TruncatedBytes *int64          `json:"truncated_bytes"`
		SettledUSD     json.RawMessage `json:"settled_usd"`
	}{Receipt: &r}
	if json.Unmarshal(raw, &wire) != nil || wire.ExitStatus == nil || wire.RowsWritten == nil ||
		wire.TruncatedBytes == nil {
		return Receipt{}, errors.New("receipt requires v1 terminal fields including exit status, row count, truncation and settled spend")
	}
	_, exact := decodeGateUSD(wire.SettledUSD)
	if exact == nil {
		return Receipt{}, errors.New("receipt requires valid settled spend")
	}
	r.ExitStatus, r.RowsWritten, r.TruncatedBytes = *wire.ExitStatus, *wire.RowsWritten, *wire.TruncatedBytes
	r.SettledUSD, r.settledUSD = json.Number(wire.SettledUSD), exact
	start, startErr := time.Parse(time.RFC3339, r.StartedAt)
	end, endErr := time.Parse(time.RFC3339, r.EndedAt)
	if r.Version != 1 || r.RunID == "" || (r.Arm != baseArm && r.Arm != candidateArm) ||
		r.Set == "" || r.Repeat < 1 || r.Attempt < 1 || !gateFilePath(r.InvocationID) || path.Base(r.InvocationID) != r.InvocationID ||
		strings.TrimSpace(r.ImageID) == "" || !validHex(r.GitSHA, 40) || !validSHA256(r.EnvSHA256) ||
		(r.RenderedConfigSHA256 != "" && !validSHA256(r.RenderedConfigSHA256)) ||
		(r.VocabularySHA256 != "" && !validSHA256(r.VocabularySHA256)) ||
		!validSHA256(r.QuestionsSHA256) || (r.ExitStatus == 0 || r.OutputSHA256 != "") && !validSHA256(r.OutputSHA256) ||
		r.RowsWritten < 0 || r.TruncatedBytes < 0 || strings.TrimSpace(r.Ledger) == "" ||
		startErr != nil || endErr != nil || end.Before(start) {
		return Receipt{}, errors.New("invalid v1 receipt identity, digests or terminal evidence")
	}
	r.startedAt, r.endedAt = start, end
	return r, nil
}

// Keep exact amounts for cap checks and keep the existing numeric report fields.
func decodeGateUSD(raw json.RawMessage) (*float64, *big.Rat) {
	var reported *float64
	if json.Unmarshal(raw, &reported) != nil || reported == nil {
		return nil, nil
	}
	exact, ok := new(big.Rat).SetString(string(raw))
	if !ok || exact.Sign() < 0 {
		return nil, nil
	}
	return reported, exact
}

func receiptOutput(root *os.Root, receipt Receipt) ([]byte, error) {
	name := path.Join("outputs", receipt.InvocationID+".jsonl")
	if receipt.OutputSHA256 == "" {
		if receipt.RowsWritten == 0 {
			_, err := root.Lstat(name)
			if errors.Is(err, os.ErrNotExist) {
				return nil, nil
			}
			if err != nil {
				return nil, errors.New("cannot inspect invocation output")
			}
		}
		return nil, errors.New("failed attempt output requires output_sha256")
	}
	raw, err := root.ReadFile(name)
	if err != nil {
		return nil, errors.New("cannot read invocation output")
	}
	if sha256Hex(raw) != receipt.OutputSHA256 {
		return nil, errors.New("output hash differs from receipt")
	}
	return raw, nil
}

func checkResponseDomain(status, responseDomain, domain string) error {
	if status == "completed" && responseDomain != domain {
		return errors.New("completed response domain differs from manifest")
	}
	return nil
}

func checkFailedOutput(root *os.Root, receipt Receipt, domain string) error {
	raw, err := receiptOutput(root, receipt)
	if err != nil || domain == "" {
		return err
	}
	return readJSONLines(bytes.NewReader(raw), func(raw []byte) error {
		var row struct {
			Response struct {
				Status string `json:"status"`
				Domain string `json:"domain"`
			} `json:"response"`
		}
		// Incomplete JSON leaves the response empty. A completed response with
		// an invalid domain type still fails the domain check.
		_ = json.Unmarshal(raw, &row)
		return checkResponseDomain(row.Response.Status, row.Response.Domain, domain)
	})
}

func readInvocation(root *os.Root, receipt Receipt, questions map[string]frozenQuestion) (Invocation, string, error) {
	raw, err := receiptOutput(root, receipt)
	if err != nil {
		return Invocation{}, "", err
	}
	spend, _ := receipt.SettledUSD.Float64() // Checked when decoding the receipt.
	invocation := Invocation{Set: receipt.Set, Repeat: receipt.Repeat, SettledUSD: spend}
	indices := make(map[string]int, len(questions))
	chains := make(map[string]ChainRecord)
	var settingsHash string
	err = readJSONLines(bytes.NewReader(raw), func(raw []byte) error {
		row, err := DecodeRow(raw)
		if err != nil {
			return err
		}
		question, ok := questions[row.ID]
		if _, duplicate := indices[row.ID]; !ok || duplicate {
			return errors.New("unexpected or duplicate output row")
		}
		if row.Arm != receipt.Arm || row.SnapshotID != receipt.RunID || row.Manifest != receipt.QuestionsSHA256 {
			return fmt.Errorf("output row %s bindings do not match receipt: want arm %q, snapshot_id equal to run_id, manifest equal to the set file sha256 %s", row.ID, receipt.Arm, receipt.QuestionsSHA256)
		}
		if question.route != AskRoute {
			if err := checkResponseDomain(row.Response.Status, row.Response.Domain, question.Domain); err != nil {
				return err
			}
		}
		if !validSHA256(row.SettingsHash) || settingsHash != "" && row.SettingsHash != settingsHash {
			return errors.New("missing or mixed settings hash within invocation")
		}
		settingsHash = row.SettingsHash
		if question.turn > 0 {
			var record ChainRecord
			if err := json.Unmarshal(raw, &record); err != nil {
				return fmt.Errorf("turn %q: invalid chain fields: %w", row.ID, err)
			}
			if record.RunID != receipt.InvocationID {
				return fmt.Errorf("turn %q invocation run id differs from receipt", row.ID)
			}
			chains[row.ID] = record
		}
		indices[row.ID] = len(invocation.Rows)
		invocation.Rows = append(invocation.Rows, row)
		return nil
	})
	if err != nil {
		return Invocation{}, "", err
	}
	if len(indices) != len(questions) {
		return Invocation{}, "", errors.New("missing output row")
	}
	if len(indices) != receipt.RowsWritten {
		return Invocation{}, "", fmt.Errorf("receipt row count %d differs from output count %d", receipt.RowsWritten, len(indices))
	}
	for _, row := range invocation.Rows {
		question := questions[row.ID]
		if question.turn != 1 {
			continue
		}
		var chain ChainReplay
		for ordinal := 1; ; ordinal++ {
			id := TurnID(question.chainID, ordinal)
			record, ok := chains[id]
			if !ok {
				break
			}
			history, err := chain.VerifyTurn(receipt.HistoryProfile, ordinal, questions[id].Input, questions[id].route, record)
			if err != nil {
				return Invocation{}, "", fmt.Errorf("turn %q: %w", id, err)
			}
			invocation.Rows[indices[id]].history = history
		}
	}
	return invocation, settingsHash, nil
}
