// Package evidencefixture reads the synthetic bilingual evidence trial.
// Callers use Input to construct model-visible records and consult the
// separately judged source set and answer only after selection.
package evidencefixture

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"
)

type Input struct {
	ID                         int
	Group, Lang, Domain, Query string
	Sources                    []string
}
type Case struct {
	Input
	Gold   []int
	Answer string
}

func Read() ([]Case, error) {
	f, err := os.Open("../../eval/retrieval/evidence/questions.jsonl")
	if err != nil {
		return nil, err
	}
	defer f.Close()
	dec := json.NewDecoder(f)
	var out []Case
	for {
		var row Case
		if err := dec.Decode(&row); err == io.EOF {
			break
		} else if err != nil {
			return nil, err
		}
		if row.ID != len(out) || row.Answer == "" || len(row.Gold) == 0 {
			return nil, fmt.Errorf("invalid evidence row %d", row.ID)
		}
		for _, id := range row.Gold {
			if id < 0 || id >= len(row.Sources) {
				return nil, fmt.Errorf("missing source on row %d", row.ID)
			}
		}
		out = append(out, row)
	}
	return out, nil
}

type Record struct{ ID, Title, Category, Brand, Value string }

func (q Input) Products() []Record {
	if q.Group != "ordinary" && q.Group != "approx" {
		return nil
	}
	var out []Record
	for i, s := range q.Sources {
		fields := strings.Split(s, " — ")
		r := Record{ID: fmt.Sprintf("%d-%d", q.ID, i), Title: fields[0]}
		r.Category, r.Brand, _ = strings.Cut(fields[1], " (")
		r.Brand = strings.TrimSuffix(r.Brand, ")")
		if len(fields) > 2 {
			r.Value = fields[2]
		}
		out = append(out, r)
	}
	return out
}
