package evalgate

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestRound2GoldCreditsRejectedCrossStoreMarker(t *testing.T) {
	const chunk = "0123456789abcdef0123456789abcdef"
	const raw = "Reading alpha [[" + chunk + "]] or reading beta [[other: fixture:p1]]?"
	f := newGateFixture()
	f.manifest.Kind = "promotion"
	f.manifest.Sets = append(f.manifest.Sets, SetSpec{Name: "gold", Repeats: 3, Kind: "fixed"})
	f.gold["g1"] = Gold{RowID: "g1", Absolute: true, Expect: "ask_back", Alternatives: "none", ReadingsAll: [][]string{{"reading alpha"}, {"reading beta"}}, CiteGroups: [][]string{{chunk}, {"record:fixture:p1"}}}
	for repeat := 1; repeat <= 3; repeat++ {
		row := Row{ID: "g1", Arm: "base", Response: Response{OutputText: "Reading alpha or reading beta?"}}
		f.base = append(f.base, Invocation{Set: "gold", Repeat: repeat, Rows: []Row{row}})
		row.Arm, row.PreCleaningReply = "candidate", raw
		row.Response.OutputText = "Reading alpha  or reading beta [[other: fixture:p1]]?"
		f.candidate = append(f.candidate, Invocation{Set: "gold", Repeat: repeat, Rows: []Row{row}})
	}
	assertVerdict(t, f.decide(), Fail, "g")
}

func TestRound2GoldPrefixRecoveryRequiresReturnedPassage(t *testing.T) {
	const product = "fixture:p1"
	const graphID = "11111111111111111111111111111111"
	const chunk = "22222222222222222222222222222222-c1"
	const evidence = `[{"tool":"search","visible":"{\"hits\":[{\"kind\":\"product\",\"id\":\"` + graphID + `\",\"product_id\":\"` + product + `\"},{\"kind\":\"product\",\"product_id\":\"other:p2\"},{\"kind\":\"chunk\",\"id\":\"` + chunk + `\",\"snippet\":\"other:p3\"}]}"}]`
	for _, tc := range []struct {
		name, marker, cited, evidence string
		pass                          bool
	}{
		{"literal product", product, "record:" + product, "[]", false},
		{"returned literal chunk", chunk, chunk, "[]", true},
		{"recorded product", "label: " + product, "record:" + product, evidence, false},
		{"recorded graph alias", "label: " + graphID, "record:" + product, evidence, false},
		{"recorded product with no separator", "label:" + product, "record:" + product, evidence, false},
		{"recorded chunk", "label: " + chunk, chunk, evidence, true},
		{"cross store", "other: " + product, "record:" + product, evidence, false},
		{"ID in snippet", "label: other:p3", "record:other:p3", evidence, false},
		{"ID in arguments", "label: " + product, "record:" + product, `[{"tool":"get_product","arguments":{"product_id":"fixture:p1"},"error":true,"visible":"{}"}]`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := strings.Replace(reviewRow, `"pre_cleaning_reply":"Answer."`,
				`"visible_evidence":`+tc.evidence+`,"pre_cleaning_reply":"Answer [[`+tc.marker+`]]."`, 1)
			row := reviewDecode(t, raw)
			row.Response.Passages = []Passage{{ChunkID: chunk}}
			gold := Gold{Expect: "cards", Alternatives: "any", CiteGroups: [][]string{{tc.cited}}}
			if got := GoldPass(row, gold); got != tc.pass {
				t.Errorf("GoldPass = %t, want %t", got, tc.pass)
			}
		})
	}
}

func TestRound2MissingResponseCardTitle(t *testing.T) {
	base := reviewDecode(t, reviewRow)
	for _, replacement := range []string{"", `,"title":null`} {
		raw := strings.Replace(reviewRow, `"arm":"base"`, `"arm":"candidate"`, 1)
		cand := reviewDecode(t, strings.Replace(raw, `,"title":"Fixture"`, replacement, 1))
		v := reviewCompare(base, cand, reviewCardLabels(), nil)
		if !cand.Error || v.Status != Fail {
			t.Errorf("title replacement %q: Error=%t decision=%s, want true and FAIL", replacement, cand.Error, v.Status)
		}
	}
}

func TestRound2RequiredCardFields(t *testing.T) {
	for _, list := range []string{"products", "alternatives"} {
		for _, badCard := range []string{
			`{"title":"Fixture"}`, `{"product_id":null,"title":"Fixture"}`,
			`{"product_id":"fixture:p1"}`, `{"product_id":"fixture:p1","title":null}`, `null`,
		} {
			t.Run(list+"/"+badCard, func(t *testing.T) {
				const card = `{"product_id":"fixture:p1","title":"Fixture"}`
				raw := strings.Replace(reviewRow, `"arm":"base"`, `"arm":"candidate"`, 1)
				raw = strings.Replace(raw, `"products":[`+card+`],"alternatives":[]`, `"products":[],"alternatives":[]`, 1)
				raw = strings.Replace(raw, `"`+list+`":[]`, `"`+list+`":[`+badCard+`]`, 1)
				row := reviewDecode(t, raw)
				arm := ScoreArm("candidate", []Invocation{{Set: "normal", Repeat: 1, Rows: []Row{row}}}, reviewCardLabels(), nil, nil)
				if got := arm.metrics[0]; !row.Error || got.ErrorRows != 1 || got.RightCards+got.RightAlternatives != 0 || len(arm.missing) != 0 {
					t.Errorf("malformed card: error=%t metrics=%+v label requests=%+v", row.Error, got, arm.missing)
				}
			})
		}
	}
}

func TestRound2ReportIncompleteProvenance(t *testing.T) {
	for _, tc := range []struct {
		name     string
		edit     func(*Meta)
		bindings []string
	}{
		{"missing_arm_identity", func(m *Meta) {
			m.Candidate.ImageID, m.Candidate.EnvSHA256, m.Candidate.SettingsHash = "", "", ""
		}, []string{"candidate.image_id", "candidate.env_sha256", "candidate.settings_hash"}},
		{"missing_base_identity", func(m *Meta) {
			m.Base.ImageID, m.Base.EnvSHA256, m.Base.SettingsHash = "", "", ""
		}, []string{"base.image_id", "base.env_sha256", "base.settings_hash"}},
		{"partial_watermarks", func(m *Meta) {
			if err := json.Unmarshal([]byte(`{"stores":{"fixture":{}}}`), &m.Watermarks); err != nil {
				t.Fatal(err)
			}
		}, []string{"watermarks.active_release_id", "watermarks.done_documents", "watermarks.stores.fixture.product_count"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := reportFixtureMeta()
			for _, arm := range []*ArmMeta{&m.Base, &m.Candidate} {
				arm.ImageID = "sha256:" + sha256Hex([]byte("image"))
				arm.EnvSHA256, arm.SettingsHash = sha256Hex([]byte("env")), sha256Hex([]byte("settings"))
			}
			m.Watermarks = Watermarks{DoneDocuments: new(2), Stores: map[string]StoreWatermark{}}
			if tc.name == "partial_watermarks" {
				m.Watermarks = Watermarks{}
			}
			tc.edit(&m)
			j, md := Report(newGateFixture().decide(), m)
			if !strings.Contains(string(j), `"status": "INCOMPLETE"`) || !strings.HasPrefix(string(md), "# Evaluation gate INCOMPLETE\n") {
				t.Fatalf("both formats published %s", strings.SplitN(string(md), "\n", 2)[0])
			}
			for _, binding := range tc.bindings {
				reason := "missing provenance binding " + binding
				if !strings.Contains(string(j), reason) || !strings.Contains(string(md), reason) {
					t.Errorf("missing reason in JSON or Markdown: %s", reason)
				}
			}
		})
	}
}

func TestRound2ReportWatermarkPresence(t *testing.T) {
	const watermark = `{"active_release_id":null,"done_documents":0,"stores":{"fixture":{"seen_seq":0,"snapshot_seq":0,"product_count":0,"variant_count":0,"edge_count":0,"pushed_at":null,"release_id":null,"materialized_activation_seq":null}}}`
	meta := reportFixtureMeta()
	for _, field := range []struct {
		path, key, value string
	}{
		{"watermarks.", "active_release_id", "null"},
		{"watermarks.", "done_documents", "0"},
		{"watermarks.stores.fixture.", "seen_seq", "0"},
		{"watermarks.stores.fixture.", "snapshot_seq", "0"},
		{"watermarks.stores.fixture.", "product_count", "0"},
		{"watermarks.stores.fixture.", "variant_count", "0"},
		{"watermarks.stores.fixture.", "edge_count", "0"},
		{"watermarks.stores.fixture.", "pushed_at", "null"},
		{"watermarks.stores.fixture.", "release_id", "null"},
		{"watermarks.stores.fixture.", "materialized_activation_seq", "null"},
	} {
		t.Run(field.key, func(t *testing.T) {
			key := `"` + field.key + `":` + field.value
			absent := strings.Replace(strings.Replace(watermark, key+",", "", 1), ","+key, "", 1)
			inputs := []string{absent}
			if field.value == "0" {
				inputs = append(inputs, strings.Replace(watermark, key, `"`+field.key+`":null`, 1))
			}
			for _, raw := range inputs {
				if err := json.Unmarshal([]byte(raw), &meta.Watermarks); err != nil {
					t.Fatal(err)
				}
				j, md := Report(Verdict{Status: Pass}, meta)
				reason := "missing provenance binding " + field.path + field.key
				if !strings.Contains(string(j), `"status": "INCOMPLETE"`) || !strings.HasPrefix(string(md), "# Evaluation gate INCOMPLETE\n") ||
					!strings.Contains(string(j), reason) || !strings.Contains(string(md), reason) {
					t.Errorf("expected INCOMPLETE with %q in both formats for %s", reason, raw)
				}
			}
		})
	}
	if err := json.Unmarshal([]byte(watermark), &meta.Watermarks); err != nil {
		t.Fatal(err)
	}
	j, md := Report(Verdict{Status: Pass}, meta)
	if !strings.Contains(string(j), `"status": "PASS"`) || !strings.HasPrefix(string(md), "# Evaluation gate PASS\n") {
		t.Fatal("explicit numeric zeros and nullable nulls should permit PASS")
	}
}

func TestRound2ControlFloorAboveExactMean(t *testing.T) {
	var m Manifest
	if err := json.Unmarshal([]byte(`{"thresholds":{"floor":2.833334}}`), &m); err != nil {
		t.Fatal(err)
	}
	base := Arm{metrics: []Metrics{{Set: "normal", Answers: 6, RightCards: 17}}}
	assertVerdict(t, Decide(base, base, m), Incomplete, "control")
}

func TestRound2GoldRequiresExplicitAbsolute(t *testing.T) {
	for _, absolute := range []string{"", `,"absolute":null`} {
		f := newGateFixture()
		f.manifest.Kind = "promotion"
		f.manifest.Sets = append(f.manifest.Sets, SetSpec{Name: "gold", Repeats: 3, Kind: "fixed"})
		entry := `{"row_id":"g1","expect":"ask_back","alternatives":"none","must_any":[],"must_not":[],"readings_all":[],"cite_groups":[]` + absolute + `}`
		var err error
		f.gold, err = LoadGold(strings.NewReader(entry))
		if err != nil {
			continue
		}
		for repeat := 1; repeat <= 3; repeat++ {
			row := Row{ID: "g1", Arm: "base", Response: Response{OutputText: "No question."}}
			f.base = append(f.base, Invocation{Set: "gold", Repeat: repeat, Rows: []Row{row}})
			row.Arm = "candidate"
			f.candidate = append(f.candidate, Invocation{Set: "gold", Repeat: repeat, Rows: []Row{row}})
		}
		t.Errorf("absolute field %q was accepted as false, yielding %s with both arms failing gold", absolute, f.decide().Status)
	}
	gold, err := LoadGold(strings.NewReader(`{"row_id":"g1","expect":"cards","alternatives":"none","absolute":false}`))
	if err != nil || len(gold) != 1 || gold["g1"].Absolute {
		t.Fatalf("explicit false: gold=%+v err=%v", gold, err)
	}
}

func TestRound2AllEmptyControl(t *testing.T) {
	m := Manifest{Version: 1, Kind: "regression", Sets: []SetSpec{{Name: "normal", Kind: "fixed", Repeats: 1}}, Thresholds: Thresholds{Floor: "0"}}
	row := reviewDecode(t, strings.Replace(strings.Replace(reviewRow, `"output_text":"Answer."`, `"output_text":""`, 1), `{"product_id":"fixture:p1","title":"Fixture"}`, "", 1))
	if row.Error {
		t.Fatal("fixture must represent a completed empty answer")
	}
	base := ScoreArm("base", []Invocation{{Set: "normal", Repeat: 1, Rows: []Row{row}}}, Labels{}, nil, nil)
	row.Arm = "candidate"
	cand := ScoreArm("candidate", []Invocation{{Set: "normal", Repeat: 1, Rows: []Row{row}}}, Labels{}, nil, nil)
	assertVerdict(t, Decide(base, cand, m), Incomplete, "control")
	row.Arm = "base"
	row.Response.OutputText = "Completed without cards."
	base = ScoreArm("base", []Invocation{{Set: "normal", Repeat: 1, Rows: []Row{row}}}, Labels{}, nil, nil)
	assertVerdict(t, Decide(base, base, m), Incomplete, "control")
}
