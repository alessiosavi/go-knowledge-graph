package reteval

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func questionFile(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(t.TempDir(), "questions.json")
	if err := os.WriteFile(p, b, 0600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestLoadRejectsInvalidKinds(t *testing.T) {
	for _, tc := range []struct{ kind, want string }{
		{"entity", `unsupported kind "entity"`},
		{"bogus", `unsupported kind "bogus"`},
		{"chunk", `duplicate kind "chunk"`},
		{"auto", `duplicate kind "auto"`},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			set := QuestionSet{Schema: 1, Questions: []Question{{ID: "acme-question", Stratum: "single", Question: "Who owns Zorbo?", Gold: []Anchor{{Quote: "Acme owns Zorbo"}}, Kinds: []string{"chunk", "auto", tc.kind}}}}
			_, err := Load(questionFile(t, set))
			if err == nil || !strings.Contains(err.Error(), "acme-question") || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("want %s for acme-question, got %v", tc.want, err)
			}
		})
	}
}

func TestLoad(t *testing.T) {
	base := Question{ID: "s", Stratum: "single", Question: "Who owns Zorbo?", Gold: []Anchor{{Quote: "Acme owns Zorbo"}}}
	for _, tc := range []struct {
		name   string
		mutate func(*QuestionSet)
	}{
		{"schema", func(s *QuestionSet) { s.Schema = 2 }},
		{"stratum", func(s *QuestionSet) { s.Questions[0].Stratum = "other" }},
		{"single-gold", func(s *QuestionSet) { s.Questions[0].Gold = nil }},
		{"multi-gold", func(s *QuestionSet) { s.Questions[0].Stratum = "multi"; s.Questions[0].Gold = nil }},
		{"global-items", func(s *QuestionSet) { s.Questions[0].Stratum = "global" }},
		{"null-absent", func(s *QuestionSet) { s.Questions[0].Stratum = "null" }},
		{"duplicate", func(s *QuestionSet) { s.Questions = append(s.Questions, base) }},
		{"domain", func(s *QuestionSet) { s.Questions[0].Domain = "BAD" }},
		{"kind", func(s *QuestionSet) { s.Questions[0].Kinds = []string{"bogus"} }},
		{"empty-quote", func(s *QuestionSet) { s.Questions[0].Gold = []Anchor{{Quote: ""}} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := QuestionSet{Schema: 1, Questions: []Question{base}}
			tc.mutate(&s)
			if _, err := Load(questionFile(t, s)); err == nil {
				t.Fatal("want validation error")
			}
		})
	}
	s, err := Load(questionFile(t, QuestionSet{Schema: 1, Questions: []Question{base}}))
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(s.Questions[0].Kinds, []string{"chunk", "auto"}) {
		t.Fatalf("kinds = %v", s.Questions[0].Kinds)
	}
}

func TestLoadStrictJSON(t *testing.T) {
	for _, text := range []string{`{"schema":1,"questons":[]}`, `{"schema":1,"questions":[]} {}`} {
		p := filepath.Join(t.TempDir(), "bad.json")
		if err := os.WriteFile(p, []byte(text), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := Load(p); err == nil {
			t.Fatalf("accepted %s", text)
		}
	}
}

func TestLoadUTF8BOM(t *testing.T) {
	set := QuestionSet{Schema: 1, Questions: []Question{{ID: "n", Stratum: "null", Question: "Where is Unseenquillon?", Absent: []string{"Unseenquillon"}}}}
	path := questionFile(t, set)
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, append([]byte{0xef, 0xbb, 0xbf}, b...), 0600); err != nil {
		t.Fatal(err)
	}
	got, err := Load(path)
	if err != nil {
		t.Fatalf("Load with leading UTF-8 BOM: %v", err)
	}
	if len(got.Questions) != 1 || got.Questions[0].ID != "n" || !reflect.DeepEqual(got.Questions[0].Kinds, []string{"chunk", "auto"}) {
		t.Fatalf("loaded set = %+v", got)
	}
}

func TestLoadDomain(t *testing.T) {
	set := QuestionSet{Schema: 1, Questions: []Question{{ID: "q", Stratum: "null", Question: "Quillon?", Absent: []string{"Zorbo"}, Domain: "zorbotrips"}}}
	if _, err := Load(questionFile(t, set)); err != nil {
		t.Fatal(err)
	}
}

func TestLoadGoldV2(t *testing.T) {
	row := map[string]any{
		"id": "q", "question": "Quali sono le prove?", "language": "it",
		"slices": []string{"cross-language", "multi-hop", "date-window"},
		"domain": "manuals", "since": "2025-01-01", "until": "2025-12-31",
		"gold": []map[string]string{{"source": "guide.pdf", "quote": "first"}, {"source": "guide.pdf", "quote": "second"}},
	}
	load := func() (QuestionSet, error) {
		return Load(questionFile(t, map[string]any{"schema": 2, "questions": []any{row}}))
	}
	if set, err := load(); err != nil || len(set.Questions) != 1 || set.Questions[0].ID != "q" {
		t.Fatalf("load v2 = %+v, %v", set, err)
	}
	for _, field := range []string{"language", "slices", "domain", "gold"} {
		value := row[field]
		delete(row, field)
		if _, err := load(); err == nil {
			t.Errorf("missing %s accepted", field)
		}
		row[field] = value
	}
	row["until"] = "2024-12-31"
	if _, err := load(); err == nil {
		t.Fatal("inverted date window accepted")
	}
}
