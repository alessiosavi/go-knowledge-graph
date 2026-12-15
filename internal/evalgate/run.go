package evalgate

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"os"
	"reflect"
	"slices"
	"strings"
	"time"
)

// RunRecord is the run.json v1 contract shared with the runner.
type RunRecord struct {
	Version         int               `json:"version"`
	RunID           string            `json:"run_id"`
	BaseSHA         string            `json:"base_sha"`
	CandidateSHA    string            `json:"candidate_sha"`
	CapUSD          *float64          `json:"cap_usd"`
	Finalized       bool              `json:"finalized"`
	TerminalFailure *string           `json:"terminal_failure"`
	Phases          []RunPhase        `json:"phases"`
	Vocabulary      map[string]string `json:"vocabulary,omitempty"`

	capUSD *big.Rat
}

type RunPhase struct {
	At         string      `json:"at"`
	Phase      string      `json:"phase"`
	Idle       IdleProbe   `json:"idle"`
	Watermarks *Watermarks `json:"watermarks"`
}

type IdleProbe struct {
	InFlightDocuments *int `json:"in_flight_documents"`
}

type probeWindow struct {
	start, end time.Time
}

type gateRun struct {
	inputs      gateInputs
	invocations map[string][]Invocation
	meta        Meta
	issues      []Reason
}

func (g *gateRun) issue(message string) {
	g.issues = append(g.issues, Reason{Rule: "validation", Message: message})
}

// ScoreRun validates an offline artifact set and applies the gate decision.
func ScoreRun(manifestPath, runDir string) (Verdict, Meta) {
	g := loadGateRun(manifestPath, runDir)
	if len(g.issues) != 0 {
		return Verdict{Status: Incomplete, Reasons: g.issues}, g.meta
	}
	raw, err := readLabelRevision(manifestPath, g.inputs.Manifest)
	if err != nil {
		return Verdict{Status: Incomplete, Reasons: []Reason{{Rule: "validation", Message: err.Error()}}}, g.meta
	}
	g.meta.LabelRevisionDigest = sha256Hex(raw)
	labels, err := LoadLabels(bytes.NewReader(raw))
	if err != nil {
		return Verdict{Status: Incomplete, Reasons: []Reason{{Rule: "validation", Message: "labels: " + err.Error()}}}, g.meta
	}
	return compare(g.invocations[baseArm], g.invocations[candidateArm], labels, g.inputs), g.meta
}

func compare(base, candidate []Invocation, labels Labels, inputs gateInputs) Verdict {
	return Decide(
		ScoreArm(baseArm, base, labels, inputs.gold, inputs.rubrics),
		ScoreArm(candidateArm, candidate, labels, inputs.gold, inputs.rubrics),
		inputs.Manifest,
	)
}

func loadGateRun(manifestPath, runDir string) gateRun {
	g := gateRun{invocations: make(map[string][]Invocation)}
	m, manifestErr := LoadManifest(manifestPath)
	if manifestErr == nil {
		g.meta.ManifestDigest, manifestErr = m.Digest()
	}
	if manifestErr == nil {
		g.inputs, manifestErr = readGateInputs(manifestPath, m)
	}
	if manifestErr != nil {
		g.issue(manifestErr.Error())
	}

	root, err := os.OpenRoot(runDir)
	if err != nil {
		g.issue("cannot open run directory")
		return g
	}
	defer root.Close()
	run, err := readRunRecord(root)
	var window *probeWindow
	if err != nil {
		g.issue(err.Error())
	} else {
		window = g.checkRunRecord(run, m.Domain)
	}

	receipts, digest, issues := readReceipts(root)
	g.meta.ReceiptSetDigest = digest
	g.issues = append(g.issues, issues...)
	settled := map[string]*big.Rat{baseArm: new(big.Rat), candidateArm: new(big.Rat)}
	for _, r := range receipts {
		armSpend := settled[r.Arm]
		armSpend.Add(armSpend, r.settledUSD)
		if r.ExitStatus == ledgerStopExitStatus {
			g.issues = append(g.issues, r.slot().reason(fmt.Sprintf("ledger stop (exit 4) recorded on attempt %d", r.Attempt)))
		}
		if r.ExitStatus != 0 {
			g.meta.FailedAttempts = append(g.meta.FailedAttempts, r)
			if err := checkFailedOutput(root, r, m.Domain); err != nil {
				g.issues = append(g.issues, r.slot().reason("failed attempt: "+err.Error()))
			}
		}
	}
	if run.capUSD != nil {
		total := new(big.Rat).Add(settled[baseArm], settled[candidateArm])
		if total.Cmp(run.capUSD) > 0 {
			g.issue("settled spend exceeds run cap")
		}
		armCap := new(big.Rat).Quo(run.capUSD, big.NewRat(2, 1))
		for _, arm := range gateArms {
			if settled[arm].Cmp(armCap) > 0 {
				g.issue("settled spend exceeds " + arm + " arm cap")
			}
		}
	}
	if err == nil && manifestErr == nil {
		g.checkReceipts(root, run, window, receipts)
	}
	return g
}

func readRunRecord(root *os.Root) (RunRecord, error) {
	var run RunRecord
	raw, err := root.ReadFile("run.json")
	if err != nil {
		return run, errors.New("cannot read run.json")
	}
	wire := struct {
		*RunRecord
		CapUSD json.RawMessage `json:"cap_usd"`
	}{RunRecord: &run}
	if json.Unmarshal(raw, &wire) != nil {
		return run, errors.New("invalid run.json JSON or field type")
	}
	run.CapUSD, run.capUSD = decodeGateUSD(wire.CapUSD)
	return run, nil
}

func (g *gateRun) checkRunRecord(run RunRecord, domain string) *probeWindow {
	g.meta.RunID, g.meta.CapUSD, g.meta.Vocabulary = run.RunID, run.CapUSD, run.Vocabulary
	if run.Version != 1 || strings.TrimSpace(run.RunID) == "" || !validHex(run.BaseSHA, 40) ||
		!validHex(run.CandidateSHA, 40) || run.CapUSD == nil {
		g.issue("run.json requires v1 identity, recorded arm SHAs and cap")
	}
	if !run.Finalized {
		g.issue("run.json is unfinalized")
	}
	if run.TerminalFailure != nil {
		g.issue("run.json records a terminal failure")
	}
	for domain, digest := range run.Vocabulary {
		if strings.TrimSpace(domain) == "" || !validSHA256(digest) {
			g.issue("invalid vocabulary pin in run.json")
			break
		}
	}

	validWindow := len(run.Phases) >= 2
	if !validWindow {
		g.issue("run.json requires start and end phases")
	}
	var start *Watermarks
	var window probeWindow
	var previous time.Time
	for i, phase := range run.Phases {
		want := "resume"
		switch i {
		case 0:
			want = "start"
		case len(run.Phases) - 1:
			want = "end"
		}
		at, err := time.Parse(time.RFC3339, phase.At)
		if phase.Phase != want || err != nil || at.Before(previous) {
			g.issue(fmt.Sprintf("invalid phase %d sequence or timestamp", i+1))
			validWindow = false
		}
		if i == 0 {
			window.start = at
		}
		previous = at
		if phase.Idle.InFlightDocuments == nil {
			g.issue(fmt.Sprintf("missing idle evidence in phase %d", i+1))
		} else if *phase.Idle.InFlightDocuments != 0 {
			g.issue(fmt.Sprintf("non-idle document count in phase %d", i+1))
		}
		if phase.Watermarks == nil {
			g.issue(fmt.Sprintf("missing watermarks in phase %d", i+1))
			continue
		}
		if domain != "" && phase.Watermarks.Domain != domain {
			g.issue(fmt.Sprintf("phase %d watermark domain differs from manifest", i+1))
		}
		for _, issue := range phase.Watermarks.provenanceIssues() {
			g.issue(fmt.Sprintf("phase %d: %s", i+1, issue.Message))
		}
		if i == 0 {
			start = phase.Watermarks
			g.meta.Watermarks = *start
		} else if start != nil && !reflect.DeepEqual(start, phase.Watermarks) {
			g.issue(fmt.Sprintf("watermarks differ from start in phase %d", i+1))
		}
	}
	if !validWindow {
		return nil
	}
	window.end = previous
	return &window
}

func (g *gateRun) checkReceipts(root *os.Root, run RunRecord, window *probeWindow, receipts []Receipt) {
	specs := make(map[string]SetSpec, len(g.inputs.Sets))
	for _, set := range g.inputs.Sets {
		specs[set.Name] = set
	}
	bindings := map[string]*ArmMeta{baseArm: &g.meta.Base, candidateArm: &g.meta.Candidate}
	shas := map[string]string{baseArm: run.BaseSHA, candidateArm: run.CandidateSHA}
	slots := make(map[receiptSlot][]Receipt)
	for _, receipt := range receipts {
		slot := receipt.slot()
		spec, known := specs[receipt.Set]
		if !known || receipt.Repeat > spec.Repeats {
			g.issues = append(g.issues, slot.reason("receipt outside the expected matrix"))
			continue
		}
		if receipt.RunID != run.RunID {
			g.issues = append(g.issues, slot.reason("receipt run_id differs from run.json"))
		}
		if receipt.GitSHA != shas[receipt.Arm] {
			g.issues = append(g.issues, slot.reason("receipt git_sha differs from the recorded arm SHA"))
		}
		if receipt.Arm == candidateArm && receipt.VocabularySHA256 != run.Vocabulary[g.inputs.Domain] {
			g.issues = append(g.issues, slot.reason("candidate receipt vocabulary digest differs from run.json"))
		}
		meta := bindings[receipt.Arm]
		if meta.SettingsHashes == nil {
			*meta = ArmMeta{GitSHA: receipt.GitSHA, ImageID: receipt.ImageID, EnvSHA256: receipt.EnvSHA256,
				RenderedConfigSHA256: receipt.RenderedConfigSHA256, VocabularySHA256: receipt.VocabularySHA256,
				SettingsHashes: make(map[string]string)}
		} else if meta.GitSHA != receipt.GitSHA || meta.ImageID != receipt.ImageID || meta.EnvSHA256 != receipt.EnvSHA256 ||
			meta.RenderedConfigSHA256 != receipt.RenderedConfigSHA256 || meta.VocabularySHA256 != receipt.VocabularySHA256 {
			g.issues = append(g.issues, slot.reason("mixed SHA, image, environment, rendered config or vocabulary within arm"))
		}
		slots[slot] = append(slots[slot], receipt)
	}
	for _, arm := range gateArms {
		profiles := make(map[string]string)
		for _, set := range g.inputs.Sets {
			for repeat := 1; repeat <= set.Repeats; repeat++ {
				slot := receiptSlot{arm, set.Name, repeat}
				receipt, err := successfulReceipt(slots[slot])
				if err != nil {
					g.issues = append(g.issues, slot.reason(err.Error()))
					continue
				}
				if window != nil && (receipt.startedAt.Before(window.start) || receipt.endedAt.After(window.end)) {
					g.issues = append(g.issues, slot.reason("successful receipt is outside the probe window"))
					continue
				}
				if receipt.QuestionsSHA256 != g.inputs.Files[set.File] {
					g.issues = append(g.issues, slot.reason("receipt questions_sha256 differs from manifest"))
					continue
				}
				invocation, settings, err := readInvocation(root, receipt, g.inputs.questions[set.Name])
				if err != nil {
					g.issues = append(g.issues, slot.reason(err.Error()))
					continue
				}
				hashes := bindings[arm].SettingsHashes
				if previous := hashes[set.Name]; previous != "" && previous != settings {
					g.issues = append(g.issues, slot.reason("settings hash differs across repeats of arm and set"))
					continue
				}
				if previous, ok := profiles[set.Name]; ok && previous != receipt.HistoryProfile {
					g.issues = append(g.issues, slot.reason("history profile differs across repeats of arm and set"))
					continue
				}
				profiles[set.Name] = receipt.HistoryProfile
				hashes[set.Name] = settings
				g.invocations[arm] = append(g.invocations[arm], invocation)
			}
		}
		if meta := bindings[arm]; len(meta.SettingsHashes) > 0 {
			canonical, _ := json.Marshal(meta.SettingsHashes)
			meta.SettingsHash = sha256Hex(canonical)
		}
	}
}

func successfulReceipt(attempts []Receipt) (Receipt, error) {
	attempts = slices.Clone(attempts)
	slices.SortFunc(attempts, func(a, b Receipt) int { return a.Attempt - b.Attempt })
	var success Receipt
	for i, receipt := range attempts {
		if i > 0 && attempts[i-1].Attempt == receipt.Attempt {
			return Receipt{}, errors.New("duplicate receipt attempt")
		}
		if receipt.ExitStatus == 0 {
			if success.Attempt != 0 {
				return Receipt{}, errors.New("multiple successful receipts")
			}
			success = receipt
		}
	}
	if success.Attempt == 0 {
		return Receipt{}, errors.New("missing successful receipt")
	}
	if success.Attempt != attempts[len(attempts)-1].Attempt {
		return Receipt{}, errors.New("successful receipt is not the terminal attempt")
	}
	// Attempts are positive and distinct, and success is the largest attempt.
	if success.Attempt != len(attempts) {
		return Receipt{}, errors.New("missing attempt evidence")
	}
	return success, nil
}
