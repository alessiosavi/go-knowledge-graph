package reteval

import (
	"encoding/json"
	"fmt"
	"io"
	"math"
	"slices"
)

// NameRow freezes paired rankings at the surface's actual cutoff. A development
// row only reserves its name and acceptable IDs, never contributes to metrics.
type NameRow struct {
	Snapshot  string           `json:"snapshot"`
	ID        string           `json:"id"`
	Kind      string           `json:"kind"`
	Slice     string           `json:"slice"`
	Name      string           `json:"name,omitempty"`
	Split     string           `json:"split,omitempty"`
	Gold      []string         `json:"gold"`
	Baseline  []string         `json:"baseline"`
	Candidate []string         `json:"candidate"`
	Cited     []string         `json:"cited,omitempty"`
	Latency   map[string]int64 `json:"latency_us,omitempty"`
}

type NameRanking struct {
	Hit1   float64 `json:"hit_1"`
	Hit3   float64 `json:"hit_3"`
	Hit10  float64 `json:"hit_10"`
	MRR    float64 `json:"mrr"`
	NDCG10 float64 `json:"ndcg_10"`
}
type Percentiles struct {
	N   int   `json:"n"`
	P50 int64 `json:"p50"`
	P95 int64 `json:"p95"`
	P99 int64 `json:"p99"`
}
type NameGroup struct {
	N              int                    `json:"n"`
	Negatives      int                    `json:"negatives"`
	WrongCitations int                    `json:"wrong_citations"`
	Lost           int                    `json:"lost"`
	Gained         int                    `json:"gained"`
	NewIntrusions  int                    `json:"new_intrusions"`
	Baseline       NameRanking            `json:"baseline"`
	Candidate      NameRanking            `json:"candidate"`
	Latency        map[string]Percentiles `json:"latency_us"`
	samples        map[string][]int64
}
type NameReport struct {
	Schema   int                   `json:"schema"`
	Snapshot string                `json:"snapshot"`
	Groups   map[string]*NameGroup `json:"groups"`
}

func distinctIDs(ids []string) []string {
	seen := make(map[string]bool, len(ids))
	out := ids[:0]
	for _, id := range ids {
		if !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	return out
}

func (s *NameRanking) add(ids, gold []string) {
	best := 0
	ideal, actual := 0., 0.
	for i := range min(10, len(gold)) {
		ideal += 1 / math.Log2(float64(i+2))
	}
	for i, id := range ids {
		if !slices.Contains(gold, id) {
			continue
		}
		if best == 0 {
			best = i + 1
		}
		if i < 10 {
			actual += 1 / math.Log2(float64(i+2))
		}
	}
	if best > 0 {
		s.MRR += 1 / float64(best)
		if best == 1 {
			s.Hit1++
		}
		if best <= 3 {
			s.Hit3++
		}
		if best <= 10 {
			s.Hit10++
		}
		s.NDCG10 += actual / ideal
	}
}

// ScoreNames scores a frozen JSON stream without access to a graph or model.
func ScoreNames(input io.Reader) (NameReport, error) {
	r := NameReport{Schema: 1, Groups: map[string]*NameGroup{}}
	seen := map[string]bool{}
	dev := map[[3]string]bool{}
	dec := json.NewDecoder(input)
	dec.DisallowUnknownFields()
	for {
		var row NameRow
		if err := dec.Decode(&row); err == io.EOF {
			break
		} else if err != nil {
			return r, err
		}
		if r.Snapshot == "" {
			r.Snapshot = row.Snapshot
		}
		if row.Snapshot == "" || r.Snapshot != row.Snapshot || row.ID == "" || seen[row.ID] || row.Slice == "" || (row.Kind != "product" && row.Kind != "entity") || row.Gold == nil || !slices.Contains([]string{"", "dev", "test"}, row.Split) {
			return r, fmt.Errorf("invalid, duplicate or mismatched name row %q", row.ID)
		}
		seen[row.ID] = true
		isDev := row.Split == "dev"
		check := func(field, value string) error {
			key := [3]string{row.Kind, field, value}
			if split, ok := dev[key]; ok && split != isDev {
				return fmt.Errorf("row %q shares %s across splits", row.ID, field)
			}
			dev[key] = isDev
			return nil
		}
		if row.Name != "" {
			if err := check("name", Fold(row.Name)); err != nil {
				return r, err
			}
		}
		for _, id := range row.Gold {
			if err := check("gold", id); err != nil {
				return r, err
			}
		}
		for _, ids := range [][]string{row.Baseline, row.Candidate, row.Gold, row.Cited} {
			if slices.Contains(ids, "") {
				return r, fmt.Errorf("empty id in row %q", row.ID)
			}
		}
		if isDev {
			continue
		}
		if row.Baseline == nil || row.Candidate == nil {
			return r, fmt.Errorf("missing ranking in row %q", row.ID)
		}
		key := row.Kind + "/" + row.Slice
		g := r.Groups[key]
		if g == nil {
			g = &NameGroup{samples: map[string][]int64{}, Latency: map[string]Percentiles{}}
			r.Groups[key] = g
		}
		row.Gold = distinctIDs(row.Gold)
		row.Baseline = distinctIDs(row.Baseline)
		row.Candidate = distinctIDs(row.Candidate)
		g.N++
		if len(row.Gold) == 0 {
			g.Negatives++
			if len(row.Baseline) == 0 && len(row.Candidate) > 0 {
				g.NewIntrusions++
			}
		}
		g.Baseline.add(row.Baseline, row.Gold)
		g.Candidate.add(row.Candidate, row.Gold)
		for _, id := range row.Gold {
			before, after := slices.Contains(row.Baseline, id), slices.Contains(row.Candidate, id)
			if before && !after {
				g.Lost++
			}
			if after && !before {
				g.Gained++
			}
		}
		for _, id := range distinctIDs(row.Cited) {
			if !slices.Contains(row.Gold, id) {
				g.WrongCitations++
			}
		}
		for stage, us := range row.Latency {
			if us < 0 {
				return r, fmt.Errorf("negative latency in row %q", row.ID)
			}
			g.samples[stage] = append(g.samples[stage], us)
		}
	}
	if len(r.Groups) == 0 {
		return r, fmt.Errorf("no evaluation rows")
	}
	for _, g := range r.Groups {
		n := float64(max(1, g.N-g.Negatives))
		for _, s := range []*NameRanking{&g.Baseline, &g.Candidate} {
			s.Hit1 /= n
			s.Hit3 /= n
			s.Hit10 /= n
			s.MRR /= n
			s.NDCG10 /= n
		}
		for name, v := range g.samples {
			slices.Sort(v)
			at := func(p int) int64 { return v[(len(v)*p-1)/100] }
			g.Latency[name] = Percentiles{len(v), at(50), at(95), at(99)}
		}
		g.samples = nil
	}
	return r, nil
}
