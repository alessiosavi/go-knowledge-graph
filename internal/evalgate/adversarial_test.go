package evalgate

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

const reviewRow = `{"id":"q1","arm":"base","route":"responses","http_status":200,"pre_cleaning_reply":"Answer.","response":{"contract":"gkg-answer/2","id":"ask_000000000000000000000000","object":"agent.response","created_at":1,"domain":"fixture","conversation_id":"conv_000000000000000000000000","status":"completed","output_text":"Answer.","products":[{"product_id":"fixture:p1","title":"Fixture"}],"alternatives":[],"passages":[],"warnings":[],"usage":{"input_tokens":0,"output_tokens":0,"total_tokens":0,"steps":0,"tool_calls":0,"estimated":false}}}`

func reviewDecode(t *testing.T, raw string) Row {
	t.Helper()
	row, err := DecodeRow([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	return row
}

func reviewCompare(base, candidate Row, labels Labels, rubrics []Rubric) Verdict {
	m := Manifest{Version: 1, Kind: "regression", Sets: []SetSpec{{Name: "normal", Repeats: 1, Kind: "fixed"}}, Thresholds: Thresholds{Floor: "1"}}
	return Decide(
		ScoreArm("base", []Invocation{{Set: "normal", Repeat: 1, Rows: []Row{base}}}, labels, nil, rubrics),
		ScoreArm("candidate", []Invocation{{Set: "normal", Repeat: 1, Rows: []Row{candidate}}}, labels, nil, rubrics), m)
}

func reviewCardLabels() Labels {
	return Labels{Cards: map[CardKey]CardLabel{{Set: "normal", RowID: "q1", ProductID: "fixture:p1"}: {Verdict: "right"}}}
}

func TestAdversarialRequiredUsageFields(t *testing.T) {
	base := reviewDecode(t, reviewRow)
	if base.Error || base.Response.Usage == nil || *base.Response.Usage != (Usage{}) {
		t.Fatalf("explicit zero usage = %+v, error row = %t", base.Response.Usage, base.Error)
	}
	raw := strings.Replace(reviewRow, `"arm":"base"`, `"arm":"candidate"`, 1)
	for _, field := range []string{"input_tokens", "output_tokens", "total_tokens", "steps", "tool_calls", "estimated"} {
		initial := fmt.Sprintf(`"%s":0,`, field)
		if field == "estimated" {
			initial = `,"estimated":false`
		}
		for name, replacement := range map[string]string{
			"missing": "",
			"null":    strings.NewReplacer(":0", ":null", ":false", ":null").Replace(initial),
		} {
			t.Run(field+"/"+name, func(t *testing.T) {
				row := reviewDecode(t, strings.Replace(raw, initial, replacement, 1))
				if !row.Error {
					t.Fatal("invalid usage was accepted")
				}
				assertVerdict(t, reviewCompare(base, row, reviewCardLabels(), nil), Fail, "d")
			})
		}
	}
}

func TestAdversarialMissingRubricOutput(t *testing.T) {
	base := reviewDecode(t, reviewRow)
	raw := strings.Replace(reviewRow, `"arm":"base"`, `"arm":"candidate"`, 1)
	present := reviewDecode(t, strings.Replace(raw, `"pre_cleaning_reply":"Answer."`, `"pre_cleaning_reply":""`, 1))
	r := Rubric{Set: "normal", RowID: "q1", RubricID: "r1", Text: "Fixture rubric"}
	labels := reviewCardLabels()
	labels.Rubrics = map[RubricKey]RubricLabel{r.Key(base, 1): {Verdict: "pass"}, r.Key(present, 1): {Verdict: "pass"}}
	assertVerdict(t, reviewCompare(base, present, labels, []Rubric{r}), Pass, "")
	for name, replacement := range map[string]string{"missing": "", "null": `"pre_cleaning_reply":null,`} {
		t.Run(name, func(t *testing.T) {
			row := reviewDecode(t, strings.Replace(raw, `"pre_cleaning_reply":"Answer.",`, replacement, 1))
			if !row.Error {
				t.Fatal("invalid raw reply was accepted")
			}
			assertVerdict(t, reviewCompare(base, row, labels, []Rubric{r}), Fail, "d")
			score := ScoreArm("candidate", []Invocation{{Set: "normal", Repeat: 1, Rows: []Row{row}}}, labels, nil, []Rubric{r})
			assessment := score.rubrics[rubricRef{rowKey{"normal", "q1"}, r.RubricID}]
			if assessment.observed != 1 || assessment.passed != 0 || assessment.failed != 0 || len(score.missing) != 0 {
				t.Fatalf("error row produced rubric assessments or requests: %+v, %+v", score.rubrics, score.missing)
			}
		})
	}
}

func TestAdversarialErrorRowsCountInAbsoluteRubricMajority(t *testing.T) {
	f := newGateFixture()
	f.manifest.Sets = append(f.manifest.Sets, SetSpec{Name: "other", Repeats: 3, Kind: "fixed"})
	r := Rubric{Set: "other", RowID: "q1", RubricID: "r1", Absolute: true}
	f.rubrics = []Rubric{r}
	for repeat := 1; repeat <= 3; repeat++ {
		base := Row{ID: "q1", Arm: "base", Error: repeat > 1, PreCleaningReply: "Base."}
		candidate := Row{ID: "q1", Arm: "candidate", Error: repeat > 1, PreCleaningReply: "Candidate."}
		if repeat == 1 {
			f.labels.Rubrics[r.Key(base, repeat)] = RubricLabel{Verdict: "pass"}
			f.labels.Rubrics[r.Key(candidate, repeat)] = RubricLabel{Verdict: "pass"}
		}
		f.base = append(f.base, Invocation{Set: "other", Repeat: repeat, Rows: []Row{base}})
		f.candidate = append(f.candidate, Invocation{Set: "other", Repeat: repeat, Rows: []Row{candidate}})
	}
	assertVerdict(t, f.decide(), Fail, "g")
}

func TestAdversarialGoldMarkersInJSONKeys(t *testing.T) {
	const chunk = "0123456789abcdef0123456789abcdef"
	const wireRecord = "fixture:p1"
	f := newGateFixture()
	f.manifest.Kind = "promotion"
	f.manifest.Sets = append(f.manifest.Sets, SetSpec{Name: "gold", Repeats: 3, Kind: "fixed"})
	f.gold["fixture-gold"] = Gold{RowID: "fixture-gold", Absolute: true, Expect: "no_cards", Alternatives: "none", CiteGroups: [][]string{{chunk}, {"record:" + wireRecord}}}
	rendered := Response{OutputText: `{"[[fixture:p1]]":"Reading alpha or reading beta?"}`}
	raw := `{"[[fixture:p1]]":"Reading alpha [[` + chunk + `]] or reading beta?"}`
	for repeat := range 3 {
		f.base = append(f.base, Invocation{Set: "gold", Repeat: repeat + 1, Rows: []Row{{ID: "fixture-gold", Arm: "base", Response: rendered}}})
		f.candidate = append(f.candidate, Invocation{Set: "gold", Repeat: repeat + 1, Rows: []Row{{ID: "fixture-gold", Arm: "candidate", Response: rendered, PreCleaningReply: raw}}})
	}
	v := f.decide()
	assertVerdict(t, v, Fail, "g")
}

func TestAdversarialGroupedGoldMarkers(t *testing.T) {
	const chunk = "0123456789abcdef0123456789abcdef"
	const other = chunk + "-c1"
	gold := Gold{Expect: "no_cards", Alternatives: "none", CiteGroups: [][]string{{chunk}, {other}}}
	row := Row{Response: Response{OutputText: "Reading alpha or reading beta?", Passages: []Passage{{ChunkID: chunk}, {ChunkID: other}}}, PreCleaningReply: "Reading alpha or reading beta [[" + other + ", " + chunk + "]]?"}
	if !GoldPass(row, gold) {
		t.Fatal("a valid Responses marker group with both required IDs failed")
	}
}

func TestAdversarialRuleAAtExactThreshold(t *testing.T) {
	f := newGateFixture()
	for i := range f.base {
		f.base[i].Rows = f.base[i].Rows[:1]
		f.candidate[i].Rows = f.candidate[i].Rows[:1]
		if i == 0 {
			f.candidate[i].Rows[0].Response.Products = f.candidate[i].Rows[0].Response.Products[:2]
		} else {
			f.base[i].Rows[0].Response.Products = f.base[i].Rows[0].Response.Products[:2]
			f.candidate[i].Rows[0].Response.Products = f.candidate[i].Rows[0].Response.Products[:1]
		}
	}
	v := f.decide()
	if v.Status != Pass {
		t.Fatalf("base 7/3, candidate 4/3, T1=1; verdict=%s, reasons=%+v; want PASS", v.Status, v.Reasons)
	}
}

func TestAdversarialNullableWatermarkReport(t *testing.T) {
	var marks Watermarks
	if err := json.Unmarshal([]byte(`{"active_release_id":null,"done_documents":1,"stores":{"fixture":{"pushed_at":null,"release_id":null,"materialized_activation_seq":null}}}`), &marks); err != nil {
		t.Fatal(err)
	}
	j, _ := Report(newGateFixture().decide(), Meta{Watermarks: marks})
	var out struct {
		Meta struct {
			Watermarks map[string]json.RawMessage
		}
	}
	if err := json.Unmarshal(j, &out); err != nil {
		t.Fatal(err)
	}
	var stores map[string]map[string]json.RawMessage
	if err := json.Unmarshal(out.Meta.Watermarks["stores"], &stores); err != nil {
		t.Fatal(err)
	}
	if string(out.Meta.Watermarks["active_release_id"]) != "null" ||
		string(stores["fixture"]["release_id"]) != "null" ||
		string(stores["fixture"]["pushed_at"]) != "null" ||
		string(stores["fixture"]["materialized_activation_seq"]) != "null" {
		t.Fatalf("nullable watermark evidence changed in report: active_release_id=%s store=%s", out.Meta.Watermarks["active_release_id"], out.Meta.Watermarks["stores"])
	}
}

func TestAdversarialMissingReportProvenance(t *testing.T) {
	j, md := Report(newGateFixture().decide(), Meta{})
	if !strings.Contains(string(j), `"status": "INCOMPLETE"`) || !strings.HasPrefix(string(md), "# Evaluation gate INCOMPLETE\n") {
		t.Fatal("both formats must report INCOMPLETE without provenance")
	}
	for _, binding := range []string{"base.git_sha", "candidate.git_sha", "manifest_digest", "receipt_set_digest", "label_revision_digest", "watermarks"} {
		reason := "missing provenance binding " + binding
		if !strings.Contains(string(j), reason) || !strings.Contains(string(md), reason) {
			t.Errorf("missing reason in JSON or Markdown: %s", reason)
		}
	}
}

func TestAdversarialWrongAlternativeRuleB(t *testing.T) {
	f := newGateFixture()
	for i := range f.candidate {
		f.candidate[i].Rows[0].Response.Alternatives = []Card{{ProductID: "wrong"}}
	}
	assertVerdict(t, f.decide(), Fail, "b")
	for i := range f.base {
		f.base[i].Rows[0].Response.Alternatives = []Card{{ProductID: "wrong"}}
	}
	assertVerdict(t, f.decide(), Pass, "")
	for _, inv := range f.candidate {
		row := &inv.Rows[1]
		row.Response.Products = append(row.Response.Products, Card{ProductID: "wrong"})
	}
	assertVerdict(t, f.decide(), Fail, "b")
}

func TestAdversarialRuleBAtExactThreshold(t *testing.T) {
	f := newGateFixture()
	for armIndex, arm := range [][]Invocation{f.base, f.candidate} {
		for i := range arm {
			inv := Invocation{Set: "other", Repeat: arm[i].Repeat}
			for rowIndex := range 4 {
				row := arm[i].Rows[0]
				row.ID = fmt.Sprintf("other-%d", rowIndex)
				key := CardKey{Set: "other", RowID: row.ID, ProductID: "wrong"}
				f.labels.Cards[key] = CardLabel{Verdict: "wrong"}
				row.Response.Products = nil
				if i*4+rowIndex < 2+armIndex*3 {
					row.Response.Products = []Card{{ProductID: "wrong"}}
				}
				inv.Rows = append(inv.Rows, row)
			}
			if armIndex == 0 {
				f.base = append(f.base, inv)
			} else {
				f.candidate = append(f.candidate, inv)
			}
		}
	}
	f.manifest.Sets = append(f.manifest.Sets, SetSpec{Name: "other", Repeats: 3, Kind: "fixed"})
	v := f.decide()
	if v.Status != Pass {
		t.Fatalf("base 2/12, candidate 5/12, T2=0.25; verdict=%s, reasons=%+v; want PASS", v.Status, v.Reasons)
	}
}

func TestAdversarialRuleBAtDecimalThreshold(t *testing.T) {
	f := newGateFixture()
	base, candidate := f.score()
	base.metrics = append(base.metrics, Metrics{Set: "other", Repeat: 1, Answers: 10})
	candidate.metrics = append(candidate.metrics, Metrics{Set: "other", Repeat: 1, Answers: 10, WrongCards: 3})
	f.manifest.Thresholds.T2 = "0.3"
	assertVerdict(t, Decide(base, candidate, f.manifest), Pass, "")
	f.manifest.Thresholds.T2 = "0.299999"
	assertVerdict(t, Decide(base, candidate, f.manifest), Fail, "b")
}
