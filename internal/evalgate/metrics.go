package evalgate

import (
	"cmp"
	"maps"
	"math"
	"slices"
	"strings"

	"github.com/alessiosavi/GoGPUtils/mathutil"
)

// Invocation contains the answer rows and settled ledger spend from one receipt.
type Invocation struct {
	Set        string
	Repeat     int
	Rows       []Row
	SettledUSD float64
}

// Metrics describes one set and repeat in one arm.
type Metrics struct {
	Set                    string  `json:"set"`
	Repeat                 int     `json:"repeat"`
	Answers                int     `json:"answers"`
	RightCards             int     `json:"right_cards"`
	WrongCards             int     `json:"wrong_cards"`
	MeanRightCards         float64 `json:"mean_right_cards"`
	MeanWrongCards         float64 `json:"mean_wrong_cards"`
	RightAlternatives      int     `json:"right_alternatives"`
	WrongAlternatives      int     `json:"wrong_alternatives"`
	EmptyAnswers           int     `json:"empty_answers"`
	ErrorRows              int     `json:"error_rows"`
	AskBacks               int     `json:"ask_backs"`
	GoldPassed             int     `json:"gold_passed"`
	GoldRows               int     `json:"gold_rows"`
	LatencyP50MS           float64 `json:"latency_p50_ms"`
	LatencyP90MS           float64 `json:"latency_p90_ms"`
	SettledUSD             float64 `json:"settled_usd"`
	InputTokens            int64   `json:"input_tokens"`
	OutputTokens           int64   `json:"output_tokens"`
	TotalTokens            int64   `json:"total_tokens"`
	EstimatedUsageRows     int     `json:"estimated_usage_rows"`
	CardsWithoutPassageIDs int     `json:"cards_without_passage_ids"`
}

// Arm is the result of scoring one side of the comparison. The caller can
// attach artifact validation failures before passing it to Decide.
type Arm struct {
	ValidationErrors []Reason

	metrics []Metrics
	missing []Reason
	rows    map[rowKey]rowScore
	rubrics map[rubricRef]assessment
}

type rowKey struct{ set, id string }

type rowScore struct {
	repeats, repeatsWithRight int
	gold                      assessment
}

type rubricRef struct {
	rowKey
	id string
}

type assessment struct {
	absolute                 bool
	observed, passed, failed int
}

func (a *assessment) record(passed bool, absolute bool) {
	a.absolute = absolute
	a.observed++
	if passed {
		a.passed++
	} else {
		a.failed++
	}
}

func mean(count, answers int) float64 {
	if answers == 0 {
		return 0
	}
	return float64(count) / float64(answers)
}

// ScoreArm joins reusable card labels and output-specific rubric labels with
// the receipts' rows. It accepts both scoring arms and offline calibration data.
func ScoreArm(arm string, invocations []Invocation, labels Labels, gold map[string]Gold, rubrics []Rubric) Arm {
	a := Arm{rows: make(map[rowKey]rowScore), rubrics: make(map[rubricRef]assessment)}
	byRow := make(map[rowKey][]Rubric)
	for _, rubric := range rubrics {
		key := rowKey{rubric.Set, rubric.RowID}
		byRow[key] = append(byRow[key], rubric)
	}
	ordered := slices.Clone(invocations)
	slices.SortStableFunc(ordered, func(a, b Invocation) int {
		if order := strings.Compare(a.Set, b.Set); order != 0 {
			return order
		}
		return cmp.Compare(a.Repeat, b.Repeat)
	})

	seenGold := make(map[string]bool)
	missingCards := make(map[CardKey]bool)
	for _, invocation := range ordered {
		metric := Metrics{Set: invocation.Set, Repeat: invocation.Repeat, Answers: len(invocation.Rows), SettledUSD: invocation.SettledUSD}
		if math.IsNaN(metric.SettledUSD) || math.IsInf(metric.SettledUSD, 0) || metric.SettledUSD < 0 {
			a.ValidationErrors = append(a.ValidationErrors, Reason{Arm: arm, Set: metric.Set, Message: "invalid settled spend"})
			metric.SettledUSD = 0
		}
		latencies := make([]int64, 0, len(invocation.Rows))
		for _, row := range invocation.Rows {
			if row.Arm != arm {
				a.ValidationErrors = append(a.ValidationErrors, Reason{Arm: arm, Set: metric.Set, RowID: row.ID, Message: "row arm does not match invocation"})
			}
			latencies = append(latencies, row.MS)
			metric.observe(row)
			key := rowKey{invocation.Set, row.ID}
			score := a.rows[key]
			score.repeats++
			a.labelCards(arm, key, row.unscoredCards, labels, missingCards)
			right, wrong := a.labelCards(arm, key, row.Response.Products, labels, missingCards)
			metric.RightCards += right
			metric.WrongCards += wrong
			if right > 0 {
				score.repeatsWithRight++
			}
			right, wrong = a.labelCards(arm, key, row.Response.Alternatives, labels, missingCards)
			metric.RightAlternatives += right
			metric.WrongAlternatives += wrong
			if entry, ok := gold[row.ID]; ok {
				seenGold[row.ID] = true
				passed := GoldPass(row, entry)
				score.gold.record(passed, entry.Absolute)
				metric.GoldRows++
				if passed {
					metric.GoldPassed++
				}
			}
			a.rows[key] = score
			for _, rubric := range byRow[key] {
				a.scoreRubric(rubric, row, invocation.Repeat, labels)
			}
		}
		metric.MeanRightCards = mean(metric.RightCards, metric.Answers)
		metric.MeanWrongCards = mean(metric.WrongCards, metric.Answers)
		metric.LatencyP50MS = mathutil.Percentile(latencies, 50)
		metric.LatencyP90MS = mathutil.Percentile(latencies, 90)
		a.metrics = append(a.metrics, metric)
	}
	for _, id := range slices.Sorted(maps.Keys(gold)) {
		if !seenGold[id] {
			a.ValidationErrors = append(a.ValidationErrors, Reason{Arm: arm, RowID: id, Message: "gold row is absent from the arm"})
		}
	}
	for _, rubric := range rubrics {
		if _, ok := a.rows[rowKey{rubric.Set, rubric.RowID}]; !ok {
			a.ValidationErrors = append(a.ValidationErrors, Reason{Arm: arm, Set: rubric.Set, RowID: rubric.RowID, RubricID: rubric.RubricID, Message: "rubric row is absent from the arm"})
		}
	}
	return a
}

func (m *Metrics) observe(row Row) {
	if row.Error {
		m.ErrorRows++
	}
	r := row.Response
	if strings.TrimSpace(r.OutputText) == "" && len(r.Products)+len(r.Alternatives)+len(r.Passages) == 0 {
		m.EmptyAnswers++
	}
	if askBack(row) {
		m.AskBacks++
	}
	for _, card := range r.Products {
		if len(card.PassageIDs) == 0 {
			m.CardsWithoutPassageIDs++
		}
	}
	if r.Usage != nil {
		m.InputTokens += r.Usage.InputTokens
		m.OutputTokens += r.Usage.OutputTokens
		m.TotalTokens += r.Usage.TotalTokens
		if r.Usage.Estimated {
			m.EstimatedUsageRows++
		}
	}
}

func (a *Arm) labelCards(arm string, row rowKey, cards []Card, labels Labels, missing map[CardKey]bool) (right, wrong int) {
	for _, card := range cards {
		key := CardKey{Set: row.set, RowID: row.id, ProductID: card.ProductID}
		switch labels.Cards[key].Verdict {
		case "right":
			right++
		case "wrong":
			wrong++
		default:
			if !missing[key] {
				missing[key] = true
				a.missing = append(a.missing, Reason{Rule: "labels", Arm: arm, Set: key.Set, RowID: key.RowID, ProductID: key.ProductID, Message: "card or alternative label is missing or unsure"})
			}
		}
	}
	return right, wrong
}

func (a *Arm) scoreRubric(rubric Rubric, row Row, repeat int, labels Labels) {
	ref := rubricRef{rowKey{rubric.Set, rubric.RowID}, rubric.RubricID}
	result := a.rubrics[ref]
	if row.Error {
		// The repeat counts toward the majority and has no rubric verdict.
		result.absolute = rubric.Absolute
		result.observed++
		a.rubrics[ref] = result
		return
	}
	key := rubric.Key(row, repeat)
	verdict := labels.Rubrics[key].Verdict
	if verdict != "pass" && verdict != "fail" {
		a.missing = append(a.missing, Reason{Rule: "labels", Arm: key.Arm, Set: key.Set, RowID: key.RowID, RubricID: key.RubricID,
			Repeat: &key.Repeat, OutputSHA256: key.OutputSHA256, Message: "rubric label is missing or unsure"})
		return
	}
	result.record(verdict == "pass", rubric.Absolute)
	a.rubrics[ref] = result
}
