package evalgate

import (
	"strings"
	"testing"
)

func TestLoadRubricsRequiresExplicitAbsolute(t *testing.T) {
	base := `{"set":"s","row_id":"r1","rubric_id":"lang","text":"answer in the question language"`
	for name, line := range map[string]string{
		"missing": base + "}",
		"null":    base + `,"absolute":null}`,
	} {
		if _, err := LoadRubrics(strings.NewReader(line + "\n")); err == nil {
			t.Fatalf("%s absolute: want error, got nil", name)
		}
	}
	rubrics, err := LoadRubrics(strings.NewReader(base + `,"absolute":false}` + "\n"))
	if err != nil || len(rubrics) != 1 || rubrics[0].Absolute {
		t.Fatalf("explicit false: got %+v, %v", rubrics, err)
	}
	rubrics, err = LoadRubrics(strings.NewReader(base + `,"absolute":true}` + "\n"))
	if err != nil || len(rubrics) != 1 || !rubrics[0].Absolute {
		t.Fatalf("explicit true: got %+v, %v", rubrics, err)
	}
}
