package reteval

import (
	"strings"
	"testing"
)

func TestFrozenNames(t *testing.T) {
	input := `{"snapshot":"s","id":"a","kind":"product","slice":"first-letter","gold":["1","2"],"baseline":["x"],"candidate":["1","1","2"],"cited":["x"],"latency_us":{"lookup":20}}
{"snapshot":"s","id":"b","kind":"entity","slice":"ambiguous","gold":[],"baseline":[],"candidate":["3"],"cited":["3"],"latency_us":{"lookup":40}}`
	r, err := ScoreNames(strings.NewReader(input))
	if err != nil {
		t.Fatal(err)
	}
	a := r.Groups["product/first-letter"]
	if a.N != 1 || a.Candidate.Hit3 != 1 || a.Candidate.NDCG10 != 1 || a.WrongCitations != 1 || a.Baseline.Hit1 != 0 || a.Latency["lookup"].P95 != 20 {
		t.Fatalf("%+v", r)
	}
	if b := r.Groups["entity/ambiguous"]; b.Negatives != 1 || b.WrongCitations != 1 || b.NewIntrusions != 1 {
		t.Fatal(b)
	}
	for _, more := range []string{input, strings.ReplaceAll(input, `"s"`, `"t"`), `{"snapshot":"s","id":"c","kind":"product","slice":"dev","gold":["2"],"split":"dev"}`} {
		if _, err := ScoreNames(strings.NewReader(input + "\n" + more)); err == nil {
			t.Errorf("accepted conflict: %s", more)
		}
	}
}
