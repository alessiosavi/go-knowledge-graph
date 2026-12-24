package evalgate

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
)

func TestDecodeRowResponses(t *testing.T) {
	const usage = `{"input_tokens":7,"output_tokens":2,"total_tokens":9,"steps":0,"tool_calls":0,"estimated":false}`
	const raw = `{"id":"q1","arm":"base","model":"fixture","manifest":"set-sha","snapshot_id":"run1","settings_hash":"settings-sha","route":"responses","http_status":200,"response":{"contract":"gkg-answer/2","id":"result1","status":"completed","output_text":"Sample.","products":[{"product_id":"p1","title":"Part A","passage_ids":["c1"]}],"alternatives":[{"product_id":"p2","title":"Part B"}],"passages":[{"chunk_id":"c1"}],"warnings":[],"dropped":{"not_found":0},"usage":` + usage + `},"pre_cleaning_reply":"Sample. [[c1]]","visible_evidence":[],"ms":125,"calls":null}`
	row, err := DecodeRow([]byte(raw))
	if err != nil || row.Error || row.ID != "q1" || row.SettingsHash != "settings-sha" || row.Response.OutputText != "Sample." || row.Response.Products[0].ProductID != "p1" || row.Response.Alternatives[0].ProductID != "p2" || row.Response.Passages[0].ChunkID != "c1" || row.Response.Usage.TotalTokens != 9 || row.MS != 125 {
		t.Fatalf("DecodeRow = %+v, %v", row, err)
	}
	for name, changed := range map[string]string{
		"missing products":     strings.Replace(raw, `"products":[{"product_id":"p1","title":"Part A","passage_ids":["c1"]}],`, "", 1),
		"missing alternatives": strings.Replace(raw, `"alternatives":[{"product_id":"p2","title":"Part B"}],`, "", 1),
		"missing passages":     strings.Replace(raw, `"passages":[{"chunk_id":"c1"}],`, "", 1),
		"missing status":       strings.Replace(raw, `"status":"completed",`, "", 1),
		"missing usage":        strings.Replace(raw, `,"usage":`+usage, "", 1),
		"null usage":           strings.Replace(raw, usage, "null", 1),
		"incomplete":           strings.Replace(raw, `"completed"`, `"incomplete"`, 1),
		"failed":               strings.Replace(raw, `"completed"`, `"failed"`, 1),
		"non-200":              strings.Replace(raw, `"http_status":200`, `"http_status":502`, 1),
		"error class":          strings.Replace(raw, `"calls":null`, `"error_class":"timeout","calls":null`, 1),
		"unknown version":      strings.Replace(raw, `"gkg-answer/2"`, `"gkg-answer/999"`, 1),
	} {
		t.Run(name, func(t *testing.T) {
			row, err := DecodeRow([]byte(changed))
			if err != nil || !row.Error || row.ID != "q1" {
				t.Fatalf("expected identified error row, got %+v, %v", row, err)
			}
		})
	}
	if _, err := DecodeRow([]byte(`{"id":`)); err == nil {
		t.Fatal("malformed JSONL accepted")
	}
}

func TestDecideRules(t *testing.T) {
	for _, tc := range []struct {
		rule string
		edit func(*gateFixture)
	}{
		{"a", func(f *gateFixture) {
			for i := range f.candidate {
				f.candidate[i].Rows[0].Response.Products = []Card{{ProductID: "p1"}}
				f.candidate[i].Rows[1].Response.Products = []Card{{ProductID: "p1"}}
			}
		}},
		{"b", func(f *gateFixture) {
			for i := range f.candidate {
				f.candidate[i].Rows[0].Response.Products = append(f.candidate[i].Rows[0].Response.Products, Card{ProductID: "wrong"})
			}
		}},
		{"c", func(f *gateFixture) {
			f.gold["q1"] = Gold{RowID: "q1", Expect: "cards", MustAny: []string{"target"}, Alternatives: "any"}
			for i := range 2 {
				f.candidate[i].Rows[0].Response.Products[0].Title = "Unmatched"
			}
		}},
		{"d", func(f *gateFixture) { f.candidate[0].Rows[0].Error = true }},
		{"e", func(f *gateFixture) { f.candidate[0].Rows[0].Response = Response{} }},
		{"f", func(f *gateFixture) {
			f.manifest.Thresholds.T1 = "2"
			for i := range f.candidate {
				f.candidate[i].Rows[0].Response.Products = nil
			}
		}},
		{"g", func(f *gateFixture) {
			f.gold["q1"] = Gold{RowID: "q1", Absolute: true, Expect: "ask_back", Alternatives: "none"}
			f.base = f.base[:2]
			f.candidate = f.candidate[:2]
			f.manifest.Sets[0].Repeats = 2
			f.candidate[0].Rows[0].Response = Response{OutputText: "Choose?"}
			f.manifest.Thresholds.T1 = "2"
		}},
	} {
		t.Run(tc.rule, func(t *testing.T) {
			f := newGateFixture()
			tc.edit(&f)
			assertVerdict(t, f.decide(), Fail, tc.rule)
		})
	}
	assertVerdict(t, newGateFixture().decide(), Pass, "")
}

func TestDecisionPrecedenceAndViability(t *testing.T) {
	f := newGateFixture()
	f.manifest.Thresholds.Floor = "4"
	f.candidate[0].Rows[0].Response.Alternatives = []Card{{ProductID: "unlabelled"}}
	base, cand := f.score()
	base.ValidationErrors = []Reason{{Message: "receipt mismatch"}}
	assertVerdict(t, Decide(base, cand, f.manifest), Incomplete, "validation")
	assertVerdict(t, f.decide(), NeedsLabels, "labels")
	f.candidate[0].Rows[0].Response.Alternatives = nil
	assertVerdict(t, f.decide(), Incomplete, "control")

	for _, outcome := range []string{"all errors", "one error", "all empty"} {
		t.Run(outcome, func(t *testing.T) {
			f := newGateFixture()
			for i := range f.base {
				for j := range f.base[i].Rows {
					switch outcome {
					case "all errors":
						f.base[i].Rows[j].Error = true
					case "one error":
						f.base[i].Rows[j].Error = i == 0 && j == 0
					case "all empty":
						f.base[i].Rows[j].Response = Response{}
					}
				}
			}
			v := f.decide()
			assertVerdict(t, v, Incomplete, "control")
			if v.Reasons[0].Message != "control not viable" {
				t.Fatalf("control reason = %q", v.Reasons[0].Message)
			}
		})
	}
}

func TestRubricBindingAndRules(t *testing.T) {
	f := newGateFixture()
	f.rubrics = []Rubric{{Set: "normal", RowID: "q1", RubricID: "format", Text: "Fixture rubric"}}
	for _, arm := range [][]Invocation{f.base, f.candidate} {
		for i := range arm {
			label := rubricFixtureLabel(arm[i].Rows[0], arm[i].Repeat, "pass")
			f.labels.Rubrics[label.RubricKey] = label
		}
	}
	row := &f.candidate[0].Rows[0]
	row.PreCleaningReply += " changed"
	assertVerdict(t, f.decide(), NeedsLabels, "labels")
	for _, verdict := range []string{"unsure", "fail"} {
		label := rubricFixtureLabel(*row, f.candidate[0].Repeat, verdict)
		f.labels.Rubrics[label.RubricKey] = label
		if verdict == "unsure" {
			assertVerdict(t, f.decide(), NeedsLabels, "labels")
		} else {
			assertVerdict(t, f.decide(), Fail, "c")
		}
	}
	f.rubrics[0].Absolute = true
	for _, arm := range [][]Invocation{f.base, f.candidate} {
		for _, inv := range arm[:2] {
			label := rubricFixtureLabel(inv.Rows[0], inv.Repeat, "fail")
			f.labels.Rubrics[label.RubricKey] = label
		}
	}
	assertVerdict(t, f.decide(), Fail, "g")
}

func TestGoldCitationGroupsUsePreCleaningReply(t *testing.T) {
	const chunk = "0123456789abcdef0123456789abcdef"
	const otherChunk = chunk + "-c2"
	const thirdChunk = chunk + "-c3"
	gold := Gold{Expect: "ask_back", Alternatives: "none", ReadingsAll: [][]string{{"reading alpha"}, {"reading beta"}}, CiteGroups: [][]string{{chunk, otherChunk}, {thirdChunk}}}
	row := Row{Response: Response{OutputText: "Reading alpha or reading beta [[fixture:p1]]?", Passages: []Passage{{ChunkID: chunk}, {ChunkID: otherChunk}, {ChunkID: thirdChunk}}}, PreCleaningReply: "Reading alpha [[" + chunk + "]] or reading beta?"}
	if GoldPass(row, gold) {
		t.Fatal("G1-shaped answer citing only one reading passed")
	}
	row.PreCleaningReply = "Reading alpha [[" + otherChunk + "]] or reading beta [[" + thirdChunk + "]]?"
	row.Response.OutputText = "Reading alpha or reading beta?"
	if !GoldPass(row, gold) {
		t.Fatal("both pre-cleaning citation groups should pass")
	}
	row.PreCleaningReply = "Reading alpha [[" + otherChunk + "]] or reading beta [[record:fixture:p1]]?"
	if GoldPass(row, gold) {
		t.Fatal("gold record prefix is not a wire product marker")
	}
}

func TestGoldTitleAllowlistAppliesToEveryCard(t *testing.T) {
	gold := Gold{Expect: "cards", MustAny: []string{"1:5"}, MustNot: []string{"fixture banned"}, Alternatives: "any"}
	row := Row{Response: Response{Products: []Card{{Title: "Fixture 1:5"}, {Title: "Fixture 1.5"}}}}
	if GoldPass(row, gold) {
		t.Fatal("an allowed title cannot cover a card with a different token")
	}
	row.Response.Products[1].Title = "Second fixture (1:5)"
	if !GoldPass(row, gold) {
		t.Fatal("both cards with an allowed title token should pass")
	}
	row.Response.Products[1].Title = "Fixture BANNED 1:5"
	if GoldPass(row, gold) {
		t.Fatal("a prohibited title token should fail even in an allowed title")
	}
}

func TestLoadGateLabelsGoldAndRubrics(t *testing.T) {
	card := `{"set":"normal","row_id":"q1","product_id":"p1","verdict":"right","by":"judge","at":"2026-01-01T00:00:00Z"}`
	rubricVote := fmt.Sprintf(`{"set":"normal","row_id":"q1","repeat":1,"arm":"base","output_sha256":"%064x","rubric_id":"format","verdict":"pass","by":"judge","at":"2026-01-01T00:00:00Z"}`, 1)
	labels, err := LoadLabels(strings.NewReader(card + "\n" + rubricVote))
	if err != nil || len(labels.Cards) != 1 || len(labels.Rubrics) != 1 {
		t.Fatalf("LoadLabels = %+v, %v", labels, err)
	}
	if _, err := LoadLabels(strings.NewReader(card + "\n" + strings.Replace(card, "right", "wrong", 1))); err == nil {
		t.Fatal("conflicting resolved labels accepted")
	}
	if _, err := LoadLabels(strings.NewReader(strings.Replace(rubricVote, `"repeat":1,`, "", 1))); err == nil {
		t.Fatal("rubric label without repeat accepted")
	}
	gold, err := LoadGold(strings.NewReader(`{"row_id":"q1","absolute":false,"expect":"cards","must_any":["part"],"alternatives":"any"}`))
	if err != nil || gold["q1"].MustAny[0] != "part" {
		t.Fatalf("LoadGold = %+v, %v", gold, err)
	}
	rubrics, err := LoadRubrics(strings.NewReader(`{"set":"normal","row_id":"q1","rubric_id":"format","text":"Fixture rubric","absolute":true}`))
	if err != nil || len(rubrics) != 1 || !rubrics[0].Absolute {
		t.Fatalf("LoadRubrics = %+v, %v", rubrics, err)
	}
}

func TestMetricsPerSetAndRepeat(t *testing.T) {
	f := newGateFixture()
	rows := f.base[0].Rows
	rows[0].MS = 10
	rows[0].Response.Usage = &Usage{InputTokens: 7, OutputTokens: 2, TotalTokens: 9, Estimated: true}
	rows[1].MS = 30
	rows[1].Response = Response{OutputText: "Choose? "}
	f.base[0].SettledUSD = 0.125
	f.gold["q2"] = Gold{RowID: "q2", Expect: "ask_back", Alternatives: "none"}
	v := f.decide()
	got := v.Base[0]
	if got.Set != "normal" || got.Repeat != 1 || got.Answers != 2 || got.RightCards != 3 || got.MeanRightCards != 1.5 || got.AskBacks != 1 || got.EmptyAnswers != 0 || got.GoldPassed != 1 || got.LatencyP50MS != 20 || got.LatencyP90MS != 28 || got.SettledUSD != 0.125 || got.TotalTokens != 9 || got.EstimatedUsageRows != 1 || got.CardsWithoutPassageIDs != 3 {
		t.Fatalf("metrics = %+v", got)
	}
}

func TestManifestDigestAndReport(t *testing.T) {
	f := newGateFixture()
	m := f.manifest
	m.Files = map[string]string{"z.jsonl": "z", "a.jsonl": "a"}
	var reloaded Manifest
	if err := json.Unmarshal([]byte(`{"files":{"a.jsonl":"a","z.jsonl":"z"},"labels":"revision.jsonl","thresholds":{"floor":2,"t2":0.25,"t1":1},"sets":[{"kind":"fixed","repeats":3,"name":"normal","file":""}]}`), &reloaded); err != nil {
		t.Fatal(err)
	}
	digest, err := m.Digest()
	other, otherErr := reloaded.Digest()
	if err != nil || otherErr != nil || len(digest) != 64 || digest != other {
		t.Fatalf("manifest digests = %q (%v), %q (%v)", digest, err, other, otherErr)
	}
	m.Thresholds.T1 = "NaN"
	if _, err := m.Digest(); err == nil {
		t.Fatal("non-JSON threshold accepted")
	}
	base, cand := f.score()
	assertVerdict(t, Decide(base, cand, m), Incomplete, "validation")
	meta := reportFixtureMeta()
	meta.ManifestDigest = digest
	meta.Watermarks = Watermarks{
		ActiveReleaseID: new("release-id"),
		DoneDocuments:   new(2),
		Stores: map[string]StoreWatermark{"fixture": {
			SeenSeq: new(int64(1)), SnapshotSeq: new(int64(1)), ProductCount: new(int64(1)),
			VariantCount: new(int64(0)), EdgeCount: new(int64(0)), MaterializedActivationSeq: new(int64(9)),
		}},
	}
	j, md := Report(f.decide(), meta)
	if !json.Valid(j) {
		t.Fatalf("invalid JSON report: %s", j)
	}
	for _, want := range []string{"PASS", digest, meta.ReceiptSetDigest, meta.LabelRevisionDigest, meta.Base.GitSHA, meta.Candidate.GitSHA,
		meta.Base.ImageID, meta.Base.EnvSHA256, meta.Base.SettingsHash, meta.Candidate.ImageID, meta.Candidate.EnvSHA256, meta.Candidate.SettingsHash,
		"release-id", "materialized_activation_seq", "1000", "best effort", "heuristic"} {
		if !strings.Contains(string(j), want) || !strings.Contains(string(md), want) {
			t.Errorf("both report formats should contain %q", want)
		}
	}
}

func TestOfflineRescoreJourney(t *testing.T) {
	const wire = `{"id":"q1","arm":"base","route":"responses","http_status":200,"response":{"contract":"gkg-answer/2","id":"result1","status":"completed","output_text":"Fixture reply.","products":[{"product_id":"p1","title":"Fixture"}],"alternatives":[],"passages":[],"usage":{"input_tokens":7,"output_tokens":2,"total_tokens":9,"steps":0,"tool_calls":0,"estimated":false}},"pre_cleaning_reply":"Fixture reply.","ms":10}`
	baseRow, err := DecodeRow([]byte(wire))
	if err != nil || baseRow.Error {
		t.Fatalf("base fixture decode = %+v, %v", baseRow, err)
	}
	candidateWire := strings.Replace(wire, `"arm":"base"`, `"arm":"candidate"`, 1)
	candidateWire = strings.Replace(candidateWire, `"alternatives":[]`, `"alternatives":[{"product_id":"p2","title":"Alternative"}]`, 1)
	candRow, err := DecodeRow([]byte(candidateWire))
	if err != nil || candRow.Error {
		t.Fatalf("candidate fixture decode = %+v, %v", candRow, err)
	}
	m := Manifest{Version: 1, Sets: []SetSpec{{Name: "normal", Kind: "fixed", Repeats: 1}}, Thresholds: Thresholds{Floor: "1"}}
	digest, err := m.Digest()
	if err != nil {
		t.Fatal(err)
	}
	const first = `{"set":"normal","row_id":"q1","product_id":"p1","verdict":"right","by":"judge","at":"2026-01-01T00:00:00Z"}`
	meta := reportFixtureMeta()
	meta.ManifestDigest = digest
	for _, revision := range []struct {
		labels string
		status Status
	}{
		{first, NeedsLabels},
		{first + "\n" + strings.Replace(first, `"p1"`, `"p2"`, 1), Pass},
	} {
		labels, err := LoadLabels(strings.NewReader(revision.labels))
		if err != nil {
			t.Fatal(err)
		}
		base := ScoreArm("base", []Invocation{{Set: "normal", Repeat: 1, Rows: []Row{baseRow}}}, labels, nil, nil)
		cand := ScoreArm("candidate", []Invocation{{Set: "normal", Repeat: 1, Rows: []Row{candRow}}}, labels, nil, nil)
		v := Decide(base, cand, m)
		assertVerdict(t, v, revision.status, "")
		meta.LabelRevisionDigest = sha256Hex([]byte(revision.labels))
		j, md := Report(v, meta)
		if !strings.Contains(string(j), fmt.Sprintf(`"status": "%s"`, revision.status)) ||
			!strings.HasPrefix(string(md), "# Evaluation gate "+string(revision.status)+"\n") {
			t.Fatalf("report must render %s in both formats", revision.status)
		}
		for _, rendered := range []string{string(j), string(md)} {
			if !strings.Contains(rendered, meta.LabelRevisionDigest) || !strings.Contains(rendered, digest) || !strings.Contains(rendered, meta.ReceiptSetDigest) || strings.Contains(rendered, "Fixture reply.") {
				t.Fatal("report failed to bind the label revision, manifest and receipts or exposed the raw reply")
			}
		}
	}
}

func reportFixtureMeta() Meta {
	return Meta{
		Base: ArmMeta{GitSHA: strings.Repeat("a", 40), ImageID: "base-image",
			EnvSHA256: sha256Hex([]byte("base-env")), SettingsHash: sha256Hex([]byte("base-settings"))},
		Candidate: ArmMeta{GitSHA: strings.Repeat("b", 40), ImageID: "candidate-image",
			EnvSHA256: sha256Hex([]byte("candidate-env")), SettingsHash: sha256Hex([]byte("candidate-settings"))},
		ManifestDigest:      sha256Hex([]byte("manifest")),
		ReceiptSetDigest:    sha256Hex([]byte("receipts")),
		LabelRevisionDigest: sha256Hex([]byte("labels")),
		Watermarks:          Watermarks{DoneDocuments: new(0), Stores: map[string]StoreWatermark{}},
	}
}

type gateFixture struct {
	base, candidate []Invocation
	manifest        Manifest
	labels          Labels
	gold            map[string]Gold
	rubrics         []Rubric
}

func newGateFixture() gateFixture {
	f := gateFixture{
		manifest: Manifest{Sets: []SetSpec{{Name: "normal", Kind: "fixed", Repeats: 3}}, Thresholds: Thresholds{T1: "1", T2: "0.25", Floor: "2"}},
		labels:   Labels{Cards: map[CardKey]CardLabel{}, Rubrics: map[RubricKey]RubricLabel{}}, gold: map[string]Gold{},
	}
	for _, id := range []string{"q1", "q2"} {
		for _, product := range []string{"p1", "p2", "p3", "wrong"} {
			verdict := "right"
			if product == "wrong" {
				verdict = "wrong"
			}
			key := CardKey{Set: "normal", RowID: id, ProductID: product}
			f.labels.Cards[key] = CardLabel{CardKey: key, Verdict: verdict}
		}
	}
	for _, arm := range []string{"base", "candidate"} {
		for repeat := 1; repeat <= 3; repeat++ {
			inv := Invocation{Set: "normal", Repeat: repeat}
			for _, id := range []string{"q1", "q2"} {
				inv.Rows = append(inv.Rows, Row{ID: id, Arm: arm, PreCleaningReply: "Fixture reply.", Response: Response{OutputText: "Fixture reply.", Products: []Card{{ProductID: "p1", Title: "Target part"}, {ProductID: "p2", Title: "Target part"}, {ProductID: "p3", Title: "Target part"}}}})
			}
			if arm == "base" {
				f.base = append(f.base, inv)
			} else {
				f.candidate = append(f.candidate, inv)
			}
		}
	}
	return f
}

func (f gateFixture) score() (Arm, Arm) {
	return ScoreArm("base", f.base, f.labels, f.gold, f.rubrics), ScoreArm("candidate", f.candidate, f.labels, f.gold, f.rubrics)
}

func (f gateFixture) decide() Verdict {
	base, cand := f.score()
	return Decide(base, cand, f.manifest)
}

func rubricFixtureLabel(row Row, repeat int, verdict string) RubricLabel {
	digest := fmt.Sprintf("%x", sha256.Sum256([]byte(row.PreCleaningReply)))
	return RubricLabel{RubricKey: RubricKey{Set: "normal", RowID: row.ID, Repeat: repeat, Arm: row.Arm, OutputSHA256: digest, RubricID: "format"}, Verdict: verdict}
}

func assertVerdict(t *testing.T, got Verdict, status Status, rule string) {
	t.Helper()
	if got.Status != status || rule != "" && !slices.ContainsFunc(got.Reasons, func(r Reason) bool { return r.Rule == rule }) {
		t.Fatalf("verdict = %s %+v, want %s rule %q", got.Status, got.Reasons, status, rule)
	}
}
