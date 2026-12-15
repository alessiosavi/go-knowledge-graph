package evalgate

import (
	"cmp"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"maps"
	"math/big"
	"slices"
	"strconv"
	"strings"
)

const normalSet = "normal"

type Manifest struct {
	Version    int               `json:"version"`
	Domain     string            `json:"domain"`
	Kind       string            `json:"kind"`
	Sets       []SetSpec         `json:"sets"`
	Labels     string            `json:"-"`
	Gold       string            `json:"gold"`
	Rubrics    string            `json:"rubrics"`
	Thresholds Thresholds        `json:"thresholds"`
	Files      map[string]string `json:"files"`
}

type SetSpec struct {
	Name    string `json:"name"`
	File    string `json:"file"`
	Repeats int    `json:"repeats"`
	Kind    string `json:"kind"`
}

type Thresholds struct {
	T1    json.Number `json:"t1"`
	T2    json.Number `json:"t2"`
	Floor json.Number `json:"floor"`
}

// Digest hashes compact JSON in schema order with sorted file keys. Set order
// and threshold number text are preserved. Labels are supplied independently.
func (m Manifest) Digest() (string, error) {
	canonical, err := json.Marshal(m)
	if err != nil {
		return "", err
	}
	return sha256Hex(canonical), nil
}

func sha256Hex(data []byte) string { return fmt.Sprintf("%x", sha256.Sum256(data)) }

type Status string

const (
	Pass        Status = "PASS"
	Fail        Status = "FAIL"
	NeedsLabels Status = "NEEDS-LABELS"
	Incomplete  Status = "INCOMPLETE"
	Calibration Status = "CALIBRATION"
)

type Reason struct {
	Rule         string `json:"rule"`
	Arm          string `json:"arm,omitempty"`
	Set          string `json:"set,omitempty"`
	RowID        string `json:"row_id,omitempty"`
	ProductID    string `json:"product_id,omitempty"`
	RubricID     string `json:"rubric_id,omitempty"`
	Repeat       *int   `json:"repeat,omitempty"`
	OutputSHA256 string `json:"output_sha256,omitempty"`
	Message      string `json:"message"`
}

type RuleOutcome struct {
	Rule   string `json:"rule"`
	Status string `json:"status"`
}

type Verdict struct {
	Status       Status        `json:"status"`
	Reasons      []Reason      `json:"reasons"`
	Base         []Metrics     `json:"base_metrics"`
	Candidate    []Metrics     `json:"candidate_metrics"`
	RuleOutcomes []RuleOutcome `json:"rule_outcomes,omitempty"`
}

// Decide applies input validation, label completeness, control viability and
// the regression rules in that order. Receipt and watermark validation belong
// to the caller, which passes any failures in Arm.ValidationErrors.
func Decide(base, cand Arm, m Manifest) Verdict {
	v := Verdict{Status: Incomplete, Base: base.metrics, Candidate: cand.metrics}
	for _, validation := range slices.Concat(base.ValidationErrors, cand.ValidationErrors) {
		validation.Rule = "validation"
		v.Reasons = append(v.Reasons, validation)
	}
	t1, t2, floor := decimalRat(m.Thresholds.T1), decimalRat(m.Thresholds.T2), decimalRat(m.Thresholds.Floor)
	if t1 == nil || t2 == nil || floor == nil {
		v.Reasons = append(v.Reasons, Reason{Rule: "validation", Message: "invalid scoring thresholds"})
	}
	if len(v.Reasons) != 0 {
		return v
	}
	baseSets, baseTotal := summarize(base.metrics)
	candSets, candTotal := summarize(cand.metrics)
	control, candidate := baseSets[normalSet], candSets[normalSet]
	if control.answers != 0 && candidate.answers == 0 {
		v.Reasons = []Reason{{Rule: "validation", Arm: "candidate", Set: normalSet, Message: "candidate has no normal rows"}}
		return v
	}
	if v.Reasons = slices.Concat(base.missing, cand.missing); len(v.Reasons) != 0 {
		v.Status = NeedsLabels
		return v
	}
	controlMean := exactMean(control.right, control.answers)
	if control.answers == 0 || control.errors != 0 || control.cards == 0 || controlMean.Cmp(floor) < 0 {
		v.Reasons = []Reason{{Rule: "control", Arm: "base", Set: normalSet, Message: "control not viable"}}
		return v
	}

	lostRight := controlMean.Sub(controlMean, exactMean(candidate.right, candidate.answers))
	if lostRight.Cmp(t1) > 0 {
		v.Reasons = append(v.Reasons, Reason{Rule: "a", Set: normalSet, Message: "mean right cards fell beyond T1"})
	}
	for _, set := range slices.Sorted(maps.Keys(candSets)) {
		base, candidate := baseSets[set], candSets[set]
		gainedWrong := exactMean(candidate.wrong, candidate.answers)
		gainedWrong.Sub(gainedWrong, exactMean(base.wrong, base.answers))
		if gainedWrong.Cmp(t2) > 0 {
			v.Reasons = append(v.Reasons, Reason{Rule: "b", Set: set, Message: "mean wrong cards rose beyond T2"})
		}
	}
	if candTotal.errors > baseTotal.errors {
		v.Reasons = append(v.Reasons, Reason{Rule: "d", Message: "candidate has more error rows"})
	}
	if candTotal.empty > baseTotal.empty {
		v.Reasons = append(v.Reasons, Reason{Rule: "e", Message: "candidate has more empty answers"})
	}
	for key, score := range cand.rows {
		control := base.rows[key]
		if control.gold.passed > control.gold.observed/2 && score.gold.failed > score.gold.observed/2 {
			v.Reasons = append(v.Reasons, Reason{Rule: "c", Set: key.set, RowID: key.id, Message: "gold row regressed by majority"})
		}
		if key.set == normalSet && control.repeats > 0 && control.repeatsWithRight == control.repeats && score.repeatsWithRight == 0 {
			v.Reasons = append(v.Reasons, Reason{Rule: "f", Set: key.set, RowID: key.id, Message: "normal row lost all right cards in every repeat"})
		}
		if score.gold.absolute && score.gold.passed <= score.gold.observed/2 {
			v.Reasons = append(v.Reasons, Reason{Rule: "g", Set: key.set, RowID: key.id, Message: "absolute gold row lacks a candidate majority pass"})
		}
	}
	for key, score := range cand.rubrics {
		control := base.rubrics[key]
		if control.passed > control.observed/2 && score.failed > 0 {
			v.Reasons = append(v.Reasons, Reason{Rule: "c", Set: key.set, RowID: key.rowKey.id, RubricID: key.id, Message: "candidate failed a rubric passed by a control majority"})
		}
		if score.absolute && score.passed <= score.observed/2 {
			v.Reasons = append(v.Reasons, Reason{Rule: "g", Set: key.set, RowID: key.rowKey.id, RubricID: key.id, Message: "absolute rubric lacks a candidate majority pass"})
		}
	}
	slices.SortFunc(v.Reasons, func(a, b Reason) int {
		return cmp.Or(cmp.Compare(a.Rule, b.Rule), cmp.Compare(a.Set, b.Set), cmp.Compare(a.RowID, b.RowID), cmp.Compare(a.RubricID, b.RubricID))
	})
	v.Status = Pass
	if len(v.Reasons) != 0 {
		v.Status = Fail
	}
	return v
}

// decimalRat returns nil for thresholds outside the supported decimal format.
func decimalRat(threshold json.Number) *big.Rat {
	const maxDecimalPlaces = 6
	if threshold == "" {
		return new(big.Rat)
	}
	// Enforce JSON number syntax for thresholds constructed in Go as well.
	if _, err := json.Marshal(threshold); err != nil {
		return nil
	}
	mantissa := threshold.String()
	var exponent int64
	if i := strings.IndexAny(mantissa, "eE"); i >= 0 {
		parsed, err := strconv.ParseInt(mantissa[i+1:], 10, 64)
		if err != nil {
			return nil
		}
		exponent, mantissa = parsed, mantissa[:i]
	}
	_, fraction, _ := strings.Cut(mantissa, ".")
	if exponent < int64(len(fraction))-maxDecimalPlaces {
		return nil
	}
	ratio, ok := new(big.Rat).SetString(threshold.String())
	if !ok || ratio.Sign() < 0 {
		return nil
	}
	return ratio
}

func exactMean(count, answers int) *big.Rat {
	if answers == 0 {
		return new(big.Rat)
	}
	return big.NewRat(int64(count), int64(answers))
}

type totals struct{ answers, cards, right, wrong, errors, empty int }

func (t *totals) add(m Metrics) {
	t.answers += m.Answers
	wrong := m.WrongCards + m.WrongAlternatives
	t.cards += m.RightCards + m.RightAlternatives + wrong
	t.right += m.RightCards
	t.wrong += wrong
	t.errors += m.ErrorRows
	t.empty += m.EmptyAnswers
}

func summarize(metrics []Metrics) (map[string]totals, totals) {
	bySet := make(map[string]totals)
	var all totals
	for _, m := range metrics {
		set := bySet[m.Set]
		set.add(m)
		bySet[m.Set] = set
		all.add(m)
	}
	return bySet, all
}
