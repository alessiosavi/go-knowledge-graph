package reteval

import (
	"context"
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/alessiosavi/go-knowledge-graph/internal/graph"
)

type gateStore struct {
	vectorLimits []int
	chunkScopes  []graph.Scope
	window       graph.DateWindow
	anchors      map[string][]graph.GoldChunk
}

func (s *gateStore) ResolveScope(_ context.Context, slug string) (graph.Scope, error) {
	return graph.Scope{Root: slug, Domains: []string{slug, "child"}}, nil
}

func (s *gateStore) ChunksContainingInWindow(_ context.Context, quote string, w graph.DateWindow) ([]graph.GoldChunk, error) {
	s.window = w
	return s.anchors[quote], nil
}

func (*gateStore) DoneChunkTexts(context.Context, string, func(string, string) error) error {
	return nil
}

func (*gateStore) EntityTextSearchIn(context.Context, string, graph.Scope, int) ([]graph.EntitySearchRow, error) {
	return []graph.EntitySearchRow{{ID: "z-entity", Domain: "parent"}}, nil
}

func (s *gateStore) ChunkTextSearchInWindow(_ context.Context, _ string, scope graph.Scope, _ int, w graph.DateWindow) ([]graph.ChunkSearchRow, error) {
	s.chunkScopes = append(s.chunkScopes, scope)
	s.window = w
	if scope.Contains("child") {
		return []graph.ChunkSearchRow{{ID: "a-gold", Domain: "child"}}, nil
	}
	return nil, nil
}

func (s *gateStore) EntityVectorSearch(_ context.Context, _ []float64, limit int) ([]string, error) {
	s.vectorLimits = append(s.vectorLimits, limit)
	ids := []string{"foreign-1", "foreign-2", "foreign-3", "foreign-4", "foreign-5", "z-entity"}
	return ids[:min(limit, len(ids))], nil
}

func (*gateStore) EntitySearchRowsByID(context.Context, []string) ([]graph.EntitySearchRow, error) {
	return nil, nil
}

type gateEmbedder struct{}

func (gateEmbedder) EmbedQuery(context.Context, string) ([]float64, error) { return []float64{1}, nil }

func TestGateManifestAndRetrieval(t *testing.T) {
	st := &gateStore{anchors: map[string][]graph.GoldChunk{
		"gold": {{ChunkID: "a-gold", Source: "guide-p001-010.pdf", Domain: "child"}},
		"duplicate": {
			{ChunkID: "d1", Source: "guide-p001-010.pdf", Domain: "parent"},
			{ChunkID: "d2", Source: "guide-p001-010.pdf", Domain: "child"},
		},
	}}
	q := Question{ID: "valid", Question: "fixture query", Language: "en", Slices: []string{"paraphrase"},
		Domain: "parent", Since: "2025-01-01", Kinds: []string{"auto"},
		Gold: []Anchor{{Source: "guide-p001-010.pdf", Quote: "gold"}}}
	bad := q
	bad.ID = "invalid"
	bad.Gold = []Anchor{{Source: q.Gold[0].Source, Quote: "missing"}, {Source: q.Gold[0].Source, Quote: "duplicate"}}
	set := QuestionSet{Schema: 2, Questions: []Question{q, bad}}
	opt := Options{SnapshotID: "frozen", Arm: "baseline", Ks: []int{1, 2}}
	m, err := Validate(t.Context(), st, set, opt)
	if err != nil || len(m.Rows) != 1 || m.Rows[0].ID != "valid" || m.Rows[0].Anchors[0][0].ChunkID != "a-gold" ||
		!strings.Contains(m.Invalid["invalid"], "unresolved") || !strings.Contains(m.Invalid["invalid"], "ambiguous") {
		t.Fatalf("manifest = %+v, %v", m, err)
	}
	raw, err := json.Marshal(m.Rows[0])
	if err != nil {
		t.Fatal(err)
	}
	var frozen map[string]any
	if err := json.Unmarshal(raw, &frozen); err != nil || frozen["question"] != q.Question || frozen["domain"] != q.Domain {
		t.Errorf("manifest row must freeze the request question and domain: %s (%v)", raw, err)
	}
	opt.Manifest = &m
	st.anchors = nil // Both arms consume the frozen IDs without re-resolving gold.
	run := func(depth int) SearchResult {
		t.Helper()
		opt.CandidateDepth = depth
		r, err := Run(t.Context(), Deps{Store: st, Embedder: gateEmbedder{}}, set, opt)
		if err != nil || len(r.Questions) != 1 || r.Questions[0].ID != "valid" {
			t.Fatalf("run = %+v, %v", r, err)
		}
		return r.Questions[0].Search[0]
	}
	got := run(0)
	if !slices.Equal(st.vectorLimits, []int{5, 10}) || got.Recall["1"] != 1 || got.Recall["2"] != 1 ||
		got.Legs["1"]["entity_text"] != 1 || got.Legs["1"]["entity_vector"] != 0 ||
		got.Legs["2"]["entity_vector"] != 1 || got.Legs["1"]["chunk_bm25"] != 1 {
		t.Fatalf("per-K limits %v, result %+v", st.vectorLimits, got)
	}
	st.vectorLimits = nil
	if got := run(2); !slices.Equal(st.vectorLimits, []int{10}) || got.Recall["1"] != 0 {
		t.Fatalf("fixed-depth limits %v, result %+v", st.vectorLimits, got)
	}
	expected, _ := graph.ParseDateWindow(q.Since, "")
	if st.window != expected || !st.chunkScopes[0].Contains("child") {
		t.Fatalf("window=%v scopes=%v", st.window, st.chunkScopes)
	}
	opt.ExactScope = true
	if _, err := Run(t.Context(), Deps{Store: st}, set, opt); err == nil {
		t.Fatal("accepted a manifest built with a different scope mode")
	}
	opt.Manifest, opt.CandidateDepth = nil, 0
	st.anchors = map[string][]graph.GoldChunk{"gold": {{ChunkID: "a-gold", Source: q.Gold[0].Source, Domain: "child"}}}
	if exact, err := Validate(t.Context(), st, set, opt); err != nil || len(exact.Rows) != 0 || !strings.Contains(exact.Invalid["valid"], "unresolved") {
		t.Fatalf("exact manifest=%+v err=%v", exact, err)
	}
	set.Schema = 1
	opt.Arm, opt.SnapshotID = "", ""
	set.Questions = []Question{{ID: "exact", Stratum: "single", Domain: "parent", Question: q.Question,
		Gold: []Anchor{{Quote: "root"}}, Kinds: []string{"chunk"}}}
	st.anchors["root"] = []graph.GoldChunk{{ChunkID: "root", Source: "root.pdf", Domain: "parent"}}
	if _, err := Run(t.Context(), Deps{Store: st}, set, opt); err != nil || st.chunkScopes[len(st.chunkScopes)-1].Contains("child") {
		t.Fatalf("exact run scopes=%v err=%v", st.chunkScopes, err)
	}
}

func TestGateManifestRejectsMismatchedRun(t *testing.T) {
	const source = "guide.pdf"
	q := Question{ID: "fixture", Question: "What fits?", Domain: "parent", Language: "en",
		Slices: []string{"paraphrase"}, Kinds: []string{"chunk"}, Gold: []Anchor{{Source: source, Quote: "gold"}},
		AnswerItems: []AnswerItem{{Names: []string{"fixture item"}, Evidence: []Anchor{{Source: source, Quote: "item"}}}}}
	st := &gateStore{anchors: map[string][]graph.GoldChunk{
		"gold": {{ChunkID: "a-gold", Source: source, Domain: "child"}},
		"item": {{ChunkID: "b-gold", Source: source, Domain: "child"}},
	}}
	for _, tc := range []struct {
		name, want string
		mutate     func(*Manifest, *Options, *QuestionSet)
	}{
		{name: "unchanged"},
		{"snapshot", "snapshot id differs from manifest", func(_ *Manifest, opt *Options, _ *QuestionSet) {
			opt.SnapshotID = "another-snapshot"
		}},
		{"domain-override", "scope differs from manifest", func(_ *Manifest, opt *Options, _ *QuestionSet) {
			opt.Domain = "other"
		}},
		{"exact-scope", "scope differs from manifest", func(_ *Manifest, opt *Options, _ *QuestionSet) {
			opt.ExactScope = true
		}},
		{"gold-file", "gold differs from manifest", func(_ *Manifest, _ *Options, set *QuestionSet) {
			set.Questions[0].Gold = []Anchor{{Source: source, Quote: "changed gold"}}
		}},
		{"row-question", "manifest question or domain differs from gold", func(m *Manifest, _ *Options, _ *QuestionSet) {
			m.Rows[0].Question = "Where is it?"
		}},
		{"row-domain", "manifest question or domain differs from gold", func(m *Manifest, _ *Options, _ *QuestionSet) {
			m.Rows[0].Domain = "other"
		}},
		{"missing-item-start", "invalid manifest items", func(m *Manifest, _ *Options, _ *QuestionSet) {
			m.Rows[0].ItemStarts = nil
		}},
		{"wrong-item-start", "invalid manifest item size", func(m *Manifest, _ *Options, _ *QuestionSet) {
			m.Rows[0].ItemStarts[0] = 0
		}},
		{"extra-anchor", "invalid manifest anchors", func(m *Manifest, _ *Options, _ *QuestionSet) {
			m.Rows[0].Anchors = append(m.Rows[0].Anchors, m.Rows[0].Anchors[0])
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			set := QuestionSet{Schema: 2, Questions: []Question{q}}
			opt := Options{SnapshotID: "frozen", Ks: []int{1}}
			manifest, err := Validate(t.Context(), st, set, opt)
			if err != nil || len(manifest.Rows) != 1 {
				t.Fatalf("validate = %+v, %v", manifest, err)
			}
			if tc.mutate != nil {
				tc.mutate(&manifest, &opt, &set)
			}
			set, err = Load(questionFile(t, set))
			if err != nil {
				t.Fatal(err)
			}
			opt.Manifest = &manifest
			report, err := Run(t.Context(), Deps{Store: st}, set, opt)
			if tc.want == "" {
				if err != nil || len(report.Questions) != 1 || report.Questions[0].ID != q.ID {
					t.Fatalf("unchanged run = %+v, %v", report, err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("want %q, got %v", tc.want, err)
			}
		})
	}
}

func TestGatePairedBootstrap(t *testing.T) {
	deltas := [][]float64{{1, 1}, {-1}, {0}, {1}}
	opt := CompareOptions{Resamples: 1000, Seed: 29, MinFamilies: 4}
	first := pairedBootstrap(deltas, opt)
	if second := pairedBootstrap(deltas, opt); !reflect.DeepEqual(first, second) || first.Mean != .4 ||
		first.N != 5 || !first.GateEvaluable || *first.Lo >= first.Mean || *first.Hi <= first.Mean {
		t.Fatalf("first=%+v second=%+v", first, second)
	}
	flat := pairedBootstrap([][]float64{{1}, {1, 1}, {1}, {1}}, opt)
	if flat.Mean != 1 || flat.GateEvaluable || flat.Lo != nil || flat.Hi != nil {
		t.Fatalf("degenerate bootstrap = %+v", flat)
	}
}

func TestGateCompareManifest(t *testing.T) {
	st := &gateStore{anchors: map[string][]graph.GoldChunk{
		"first":  {{ChunkID: "a-gold", Source: "guide-p001-010.pdf", Domain: "child"}},
		"second": {{ChunkID: "b-gold", Source: "guide-p011-020.pdf", Domain: "child"}},
		"third":  {{ChunkID: "c-gold", Source: "other.pdf", Domain: "parent"}},
	}}
	question := func(id string, labels []string, anchors ...Anchor) Question {
		return Question{ID: id, Domain: "parent", Language: "en", Question: "fixture query",
			Slices: labels, Gold: anchors, Kinds: []string{"chunk"}}
	}
	first, second, third := Anchor{Source: "guide-p001-010.pdf", Quote: "first"},
		Anchor{Source: "guide-p011-020.pdf", Quote: "second"}, Anchor{Source: "other.pdf", Quote: "third"}
	set := QuestionSet{Schema: 2, Questions: []Question{
		question("first", []string{"paraphrase"}, first),
		question("second", []string{"paraphrase", "cross-language"}, second),
		question("third", []string{"exact-term"}, third),
		question("both", []string{"multi-hop"}, first, third),
	}}
	opt := Options{SnapshotID: "frozen", Ks: []int{1}}
	m, err := Validate(t.Context(), st, set, opt)
	if err != nil {
		t.Fatal(err)
	}
	opt.Manifest = &m
	run := func(arm string) Report {
		t.Helper()
		opt.Arm = arm
		r, err := Run(t.Context(), Deps{Store: st}, set, opt)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	base, treat := run("base"), run("treat")
	if !base.LegOverrides["chunk_same_text"] {
		t.Fatal("default grouping is missing from the report")
	}
	opt.LegOverrides = map[string]bool{"chunk_same_text": false}
	if enabled, recorded := run("ungrouped").LegOverrides["chunk_same_text"]; !recorded || enabled {
		t.Fatal("disabled grouping is missing from the report")
	}
	opt.LegOverrides = map[string]bool{"chunk_dense": true}
	withOverride := run("override")
	if !reflect.DeepEqual(base.Questions, withOverride.Questions) || !withOverride.LegOverrides["chunk_dense"] {
		t.Fatal("future read override changed results or was omitted from the report")
	}
	if got := base.Questions[3].Search[0]; got.Recall["1"] != .5 || got.EvidenceRecall["1"] != 0 {
		t.Fatalf("multi-hop result = %+v", got)
	}
	treat.Questions[1].Search[0].Recall["1"] = 1
	compare := CompareOptions{Resamples: 1000, Seed: 29}
	got, err := Compare(m, base, treat, compare)
	if err != nil {
		t.Fatal(err)
	}
	if stat := got.Slices["paraphrase"]["chunk/question/recall@1"]; stat.Mean != .5 ||
		stat.N != 2 || stat.Families != 1 {
		t.Fatalf("paired statistic = %+v", stat)
	}
	raw, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	var report struct {
		MinFamilies int                                  `json:"min_families"`
		Slices      map[string]map[string]map[string]any `json:"slices"`
	}
	if err := json.Unmarshal(raw, &report); err != nil {
		t.Fatal(err)
	}
	stat := report.Slices["paraphrase"]["chunk/question/recall@1"]
	if report.MinFamilies != 8 || stat["lo"] != nil || stat["hi"] != nil || stat["gate_evaluable"] != false {
		t.Errorf("one family cannot establish a lift: min=%d, stat=%v", report.MinFamilies, stat)
	}
	if stat := got.Slices["cross-language"]["chunk/question/recall@1"]; stat.Mean != 1 || stat.N != 1 {
		t.Fatalf("overlapping slice statistic = %+v", stat)
	}
	if _, ok := got.Slices["multi-hop"]["chunk/question/evidence_recall@1"]; !ok {
		t.Fatal("missing paired complete-evidence metric")
	}
	if repeated, err := Compare(m, base, treat, compare); err != nil || !reflect.DeepEqual(repeated, got) {
		t.Fatalf("comparison changed at fixed seed: %+v, %v", repeated, err)
	}
	compare.PartSuffix, compare.MinFamilies = "-p011-020", 2
	custom, err := Compare(m, base, treat, compare)
	if stat := custom.Slices["paraphrase"]["chunk/question/recall@1"]; err != nil || stat.Families != 2 || !stat.GateEvaluable {
		t.Fatalf("custom families = %+v, %v", custom, err)
	}
	treat.Questions = treat.Questions[:3]
	if _, err := Compare(m, base, treat, compare); err == nil {
		t.Fatal("comparison accepted a missing manifest row")
	}
}

func TestGateOriginalAndPartsShareFamily(t *testing.T) {
	const full = "manuals/guide.pdf"
	for _, source := range []string{full, "manuals/guide-p001-010.pdf", "manuals/guide-p011-020.pdf"} {
		if got := documentFamily(source); got != full {
			t.Errorf("documentFamily(%q) = %q, want %q", source, got, full)
		}
	}
}

func TestGateHoldoutFamilyDisjointness(t *testing.T) {
	manifest := func(id, source string) Manifest {
		return Manifest{Rows: []ManifestRow{{ID: id, Anchors: [][]GoldHit{{{ChunkID: id, Source: source}}}}}}
	}
	dev := manifest("dev", "manuals/guide.pdf")
	for _, tc := range []struct {
		source, suffix string
		disjoint       bool
	}{
		{"manuals/guide-p001-010.pdf", "", false},
		{"archive/guide-p001-010.pdf", "", true},
		{"manuals/guide.pdf.part1", `\.part[0-9]+`, false},
	} {
		err := CheckFamilyDisjoint(dev, manifest("holdout", tc.source), tc.suffix)
		if (err == nil) != tc.disjoint || (err != nil && !strings.Contains(err.Error(), "manuals/guide.pdf")) {
			t.Errorf("source %q, suffix %q: disjoint=%v, error=%v", tc.source, tc.suffix, tc.disjoint, err)
		}
	}
}
