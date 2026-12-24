package evalgate

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"slices"
	"strings"
)

const (
	ScorerVersion = 1
	residualRisk  = "The write fence is the control. The watermark tripwire is best effort. The document listing has no version field and caps at 1000. A title repair changes neither the product release sequence nor the done-document count. The evaluation containers use the same graph identity, so graph write access remains a risk."
	askBackNote   = "Ask-back is a heuristic. The answer has zero product cards and its trimmed output text ends in a question mark (?)."
)

type ArmMeta struct {
	GitSHA               string            `json:"git_sha"`
	ImageID              string            `json:"image_id"`
	EnvSHA256            string            `json:"env_sha256"`
	SettingsHash         string            `json:"settings_hash"`
	SettingsHashes       map[string]string `json:"settings_hashes,omitempty"`
	RenderedConfigSHA256 string            `json:"rendered_config_sha256,omitempty"`
	VocabularySHA256     string            `json:"vocabulary_sha256,omitempty"`
}

type Meta struct {
	Base                ArmMeta                `json:"base"`
	Candidate           ArmMeta                `json:"candidate"`
	ManifestDigest      string                 `json:"manifest_digest"`
	ReceiptSetDigest    string                 `json:"receipt_set_digest"`
	LabelRevisionDigest string                 `json:"label_revision_digest"`
	Watermarks          Watermarks             `json:"watermarks"`
	RunID               string                 `json:"run_id,omitempty"`
	CapUSD              *float64               `json:"cap_usd,omitempty"`
	Vocabulary          map[string]string      `json:"vocabulary,omitempty"`
	FailedAttempts      []Receipt              `json:"failed_attempts,omitempty"`
	Calibration         *CalibrationProvenance `json:"calibration,omitempty"`
}

type Watermarks struct {
	Domain          string                    `json:"domain,omitempty"`
	ActiveReleaseID *string                   `json:"active_release_id"`
	DoneDocuments   *int                      `json:"done_documents"`
	Stores          map[string]StoreWatermark `json:"stores"`

	missingNullable []string
}

type StoreWatermark struct {
	SeenSeq                   *int64  `json:"seen_seq"`
	SnapshotSeq               *int64  `json:"snapshot_seq"`
	ProductCount              *int64  `json:"product_count"`
	VariantCount              *int64  `json:"variant_count"`
	EdgeCount                 *int64  `json:"edge_count"`
	PushedAt                  *string `json:"pushed_at"`
	ReleaseID                 *string `json:"release_id"`
	MaterializedActivationSeq *int64  `json:"materialized_activation_seq"`

	missingNullable []string
}

func (w *Watermarks) UnmarshalJSON(raw []byte) error {
	type watermarks Watermarks
	var decoded watermarks
	missing, err := decodeWatermark(raw, &decoded, "active_release_id")
	if err != nil {
		return err
	}
	decoded.missingNullable = missing
	*w = Watermarks(decoded)
	return nil
}

func (w *StoreWatermark) UnmarshalJSON(raw []byte) error {
	type watermark StoreWatermark
	var decoded watermark
	missing, err := decodeWatermark(raw, &decoded, "pushed_at", "release_id", "materialized_activation_seq")
	if err != nil {
		return err
	}
	decoded.missingNullable = missing
	*w = StoreWatermark(decoded)
	return nil
}

// Required values use pointers so zero is distinguishable from omission.
// Nullable values also need the key checked to distinguish omission from null.
func decodeWatermark(raw []byte, dst any, nullableFields ...string) ([]string, error) {
	if err := json.Unmarshal(raw, dst); err != nil {
		return nil, err
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return nil, err
	}
	var missing []string
	for _, field := range nullableFields {
		if _, ok := fields[field]; !ok {
			missing = append(missing, field)
		}
	}
	return missing, nil
}

// provenanceIssues checks that the caller supplied the report bindings.
// The caller validates the receipts and watermark evidence for the run.
func (meta Meta) provenanceIssues() []Reason {
	var reasons []Reason
	missing := func(name string) {
		reasons = append(reasons, Reason{Rule: "validation", Message: "missing provenance binding " + name})
	}
	for _, binding := range []struct {
		name, value string
		length      int
	}{
		{"base.git_sha", meta.Base.GitSHA, 40},
		{"base.image_id", meta.Base.ImageID, 0},
		{"base.env_sha256", meta.Base.EnvSHA256, 64},
		{"base.settings_hash", meta.Base.SettingsHash, 64},
		{"candidate.git_sha", meta.Candidate.GitSHA, 40},
		{"candidate.image_id", meta.Candidate.ImageID, 0},
		{"candidate.env_sha256", meta.Candidate.EnvSHA256, 64},
		{"candidate.settings_hash", meta.Candidate.SettingsHash, 64},
		{"manifest_digest", meta.ManifestDigest, 64},
		{"receipt_set_digest", meta.ReceiptSetDigest, 64},
		{"label_revision_digest", meta.LabelRevisionDigest, 64},
	} {
		switch {
		case strings.TrimSpace(binding.value) == "":
			missing(binding.name)
		case binding.length != 0 && !validHex(binding.value, binding.length):
			reasons = append(reasons, Reason{Rule: "validation", Message: "invalid provenance binding " + binding.name})
		}
	}
	return append(reasons, meta.Watermarks.provenanceIssues()...)
}

func (w Watermarks) provenanceIssues() []Reason {
	var reasons []Reason
	missing := func(name string) {
		reasons = append(reasons, Reason{Rule: "validation", Message: "missing provenance binding " + name})
	}
	for _, field := range w.missingNullable {
		missing("watermarks." + field)
	}
	if w.DoneDocuments == nil {
		missing("watermarks.done_documents")
	}
	if w.Stores == nil {
		missing("watermarks.stores")
	}
	for _, name := range slices.Sorted(maps.Keys(w.Stores)) {
		store := w.Stores[name]
		prefix := "watermarks.stores." + name + "."
		for _, field := range store.missingNullable {
			missing(prefix + field)
		}
		for _, binding := range []struct {
			name  string
			value *int64
		}{
			{"seen_seq", store.SeenSeq},
			{"snapshot_seq", store.SnapshotSeq},
			{"product_count", store.ProductCount},
			{"variant_count", store.VariantCount},
			{"edge_count", store.EdgeCount},
		} {
			if binding.value == nil {
				missing(prefix + binding.name)
			}
		}
	}
	return reasons
}

// Report renders the decision and its provenance without including answers,
// rubric text, question text or environment values.
func Report(v Verdict, meta Meta) (jsonReport, markdown []byte) {
	if v.Status == Pass {
		if issues := meta.provenanceIssues(); len(issues) != 0 {
			v.Status = Incomplete
			v.Reasons = slices.Concat(v.Reasons, issues)
		}
	}
	report := struct {
		Verdict
		Meta          Meta   `json:"meta"`
		ScorerVersion int    `json:"scorer_version"`
		ResidualRisk  string `json:"residual_risk"`
		AskBackNote   string `json:"ask_back_note"`
	}{v, meta, ScorerVersion, residualRisk, askBackNote}
	jsonReport, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		// Decide emits finite metrics. An invalid caller-supplied verdict
		// cannot publish a passing report.
		v.Status = Incomplete
		v.Base, v.Candidate = nil, nil
		v.Reasons = append(slices.Clone(v.Reasons), Reason{Rule: "validation", Message: "report contains invalid metrics"})
		report.Verdict = v
		jsonReport, _ = json.MarshalIndent(report, "", "  ")
	}

	var md strings.Builder
	fmt.Fprintf(&md, "# Evaluation gate %s\n\nScorer version %d.\n\n%s\n\n%s\n", v.Status, ScorerVersion, residualRisk, askBackNote)
	if len(v.Reasons) != 0 {
		md.WriteString("\n## Reasons\n\n| Rule | Arm | Set | Row | Repeat | Product | Rubric | Output SHA-256 | Finding |\n| --- | --- | --- | --- | ---: | --- | --- | --- | --- |\n")
		for _, reason := range v.Reasons {
			var repeat string
			if reason.Repeat != nil {
				repeat = fmt.Sprint(*reason.Repeat)
			}
			fmt.Fprintf(&md, "| %s | %s | %s | %s | %s | %s | %s | %s | %s |\n", markdownCell(reason.Rule), markdownCell(reason.Arm), markdownCell(reason.Set),
				markdownCell(reason.RowID), repeat, markdownCell(reason.ProductID), markdownCell(reason.RubricID), markdownCell(reason.OutputSHA256), markdownCell(reason.Message))
		}
	}
	if len(v.RuleOutcomes) != 0 {
		md.WriteString("\n## Rule outcomes\n\n| Rule | Outcome |\n| --- | --- |\n")
		for _, result := range v.RuleOutcomes {
			fmt.Fprintf(&md, "| %s | %s |\n", result.Rule, result.Status)
		}
	}
	writeMetrics(&md, "Base", v.Base)
	writeMetrics(&md, "Candidate", v.Candidate)
	md.WriteString("\n## Provenance\n\n")
	provenance, _ := json.MarshalIndent(meta, "    ", "  ")
	fmt.Fprintf(&md, "    %s\n", provenance)
	return append(jsonReport, '\n'), []byte(md.String())
}

var markdownEscapes = strings.NewReplacer(`\`, `\\`, `|`, `\|`, "`", "\\`", "<", "&lt;", ">", "&gt;", "\r", " ", "\n", " ")

func markdownCell(s string) string { return markdownEscapes.Replace(s) }

func writeMetrics(md *strings.Builder, arm string, metrics []Metrics) {
	if len(metrics) == 0 {
		return
	}
	fmt.Fprintf(md, "\n## %s metrics\n\n", arm)
	md.WriteString("| Set | Repeat | Answers | Right cards (mean) | Wrong cards (mean) | Right alternatives | Wrong alternatives | Empty | Errors | Ask-backs | Gold passed | p50 ms | p90 ms | Settled USD | Input tokens | Output tokens | Total tokens | Estimated usage rows | Cards without passage IDs |\n")
	md.WriteString("| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |\n")
	for _, m := range metrics {
		fmt.Fprintf(md, "| %s | %d | %d | %d (%.3f) | %d (%.3f) | %d | %d | %d | %d | %d | %d/%d | %.2f | %.2f | %g | %d | %d | %d | %d | %d |\n",
			markdownCell(m.Set), m.Repeat, m.Answers, m.RightCards, m.MeanRightCards, m.WrongCards, m.MeanWrongCards, m.RightAlternatives, m.WrongAlternatives, m.EmptyAnswers,
			m.ErrorRows, m.AskBacks, m.GoldPassed, m.GoldRows, m.LatencyP50MS, m.LatencyP90MS, m.SettledUSD,
			m.InputTokens, m.OutputTokens, m.TotalTokens, m.EstimatedUsageRows, m.CardsWithoutPassageIDs)
	}
}

// PublishReport holds the directory lock until both owner-only files are published.
// A score requires an empty directory. Calibration imports can replace a report.
// JSON is written last.
func PublishReport(dir string, requireEmpty bool, evaluate func() (Verdict, Meta)) (Status, error) {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return "", err
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return "", err
	}
	defer root.Close()
	lock, err := lockGateDirectory(root)
	if err != nil {
		return "", err
	}
	defer lock.Close()
	if requireEmpty {
		if _, err := lock.Readdirnames(1); err == nil {
			return "", errors.New("--out must be a new or empty directory")
		} else if err != io.EOF {
			return "", fmt.Errorf("check report directory: %w", err)
		}
	} else if err := root.Remove("report.json"); err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", fmt.Errorf("invalidate previous report.json: %w", err)
	}

	verdict, meta := evaluate()
	reportJSON, reportMD := Report(verdict, meta)
	var result struct {
		Status Status `json:"status"`
	}
	if err := json.Unmarshal(reportJSON, &result); err != nil {
		return "", err
	}
	if err := publishGateFile(root, "report.md", reportMD); err != nil {
		return "", err
	}
	if err := publishGateFile(root, "report.json", reportJSON); err != nil {
		return "", err
	}
	return result.Status, nil
}
