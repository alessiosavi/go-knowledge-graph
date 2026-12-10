package reteval

import (
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"regexp"
	"slices"
	"strconv"

	"github.com/alessiosavi/go-knowledge-graph/internal/graph"
)

type Comparison struct {
	Schema      int                              `json:"schema"`
	SnapshotID  string                           `json:"snapshot_id"`
	ManifestSHA string                           `json:"manifest_sha256"`
	Baseline    string                           `json:"baseline"`
	Treatment   string                           `json:"treatment"`
	Resamples   int                              `json:"resamples"`
	Seed        uint64                           `json:"seed"`
	PartSuffix  string                           `json:"part_suffix,omitempty"`
	Slices      map[string]map[string]PairedStat `json:"slices"`
}

type PairedStat struct {
	Stat
	Families int `json:"family_clusters"`
}

func LoadReport(path string) (Report, error) {
	var r Report
	data, err := os.ReadFile(path)
	if err == nil {
		err = json.Unmarshal(data, &r)
	}
	return r, err
}

// Compare measures treatment minus baseline on exactly the frozen rows.
// Pairs from a family are resampled together. A row spanning families joins
// them into a single cluster, including links through rows in other slices.
func Compare(m Manifest, baseline, treatment Report, resamples int, seed uint64, partSuffix string) (Comparison, error) {
	if resamples <= 0 {
		return Comparison{}, errors.New("reteval: resamples must be positive")
	}
	rows, err := m.index()
	if err != nil {
		return Comparison{}, err
	}
	digest, err := contentHash(m)
	if err != nil {
		return Comparison{}, err
	}
	for _, r := range []Report{baseline, treatment} {
		if r.Schema != 1 || r.SnapshotID != m.SnapshotID || r.ManifestHash != digest || r.ExactScope != m.ExactScope {
			return Comparison{}, errors.New("reteval: run snapshot, manifest or scope mismatch")
		}
	}
	if baseline.Arm == "" || treatment.Arm == "" || baseline.Arm == treatment.Arm ||
		len(baseline.Ks) == 0 || !slices.Equal(baseline.Ks, treatment.Ks) || baseline.CandidateDepth != treatment.CandidateDepth {
		return Comparison{}, errors.New("reteval: comparison requires distinct arms and matching K and candidate depth")
	}
	baseRows, err := pairedRows(rows, baseline)
	if err != nil {
		return Comparison{}, err
	}
	treatRows, err := pairedRows(rows, treatment)
	if err != nil {
		return Comparison{}, err
	}
	family := documentFamily
	if partSuffix != "" {
		re, err := regexp.Compile("(?:" + partSuffix + ")$")
		if err != nil {
			return Comparison{}, fmt.Errorf("reteval: invalid part suffix: %w", err)
		}
		family = func(source string) string {
			if match := re.FindStringIndex(source); match != nil && match[0] > 0 {
				return source[:match[0]]
			}
			return source
		}
	}
	clusters := familyClusters(m.Rows, family)
	type metricValues map[string][]float64
	deltas := map[string]map[string]metricValues{}
	for _, row := range m.Rows {
		base, treat := baseRows[row.ID], treatRows[row.ID]
		if base.Stratum != treat.Stratum || base.Language != treat.Language || base.Domain != treat.Domain ||
			base.Since != treat.Since || base.Until != treat.Until || !slices.Equal(base.Slices, treat.Slices) {
			return Comparison{}, fmt.Errorf("reteval: row metadata differs for %q", row.ID)
		}
		baseMetrics, err := recallMetrics(base, baseline.Ks)
		if err != nil {
			return Comparison{}, err
		}
		treatMetrics, err := recallMetrics(treat, treatment.Ks)
		if err != nil {
			return Comparison{}, err
		}
		if len(baseMetrics) != len(treatMetrics) {
			return Comparison{}, fmt.Errorf("reteval: metrics differ for row %q", row.ID)
		}
		labels := base.Slices
		if len(labels) == 0 {
			labels = []string{base.Stratum}
		}
		for metric, before := range baseMetrics {
			after, ok := treatMetrics[metric]
			if !ok {
				return Comparison{}, fmt.Errorf("reteval: metric %q missing for row %q", metric, row.ID)
			}
			for _, label := range labels {
				if deltas[label] == nil {
					deltas[label] = map[string]metricValues{}
				}
				if deltas[label][metric] == nil {
					deltas[label][metric] = metricValues{}
				}
				values := deltas[label][metric]
				cluster := clusters[row.ID]
				values[cluster] = append(values[cluster], after-before)
			}
		}
	}
	if len(deltas) == 0 {
		return Comparison{}, errors.New("reteval: no paired retrieval metrics")
	}
	out := Comparison{Schema: 1, SnapshotID: m.SnapshotID, ManifestSHA: digest, Baseline: baseline.Arm, Treatment: treatment.Arm,
		Resamples: resamples, Seed: seed, PartSuffix: partSuffix, Slices: map[string]map[string]PairedStat{}}
	for label, metrics := range deltas {
		out.Slices[label] = map[string]PairedStat{}
		for metric, families := range metrics {
			values := make([][]float64, 0, len(families))
			for _, family := range sortedKeys(families) {
				values = append(values, families[family])
			}
			out.Slices[label][metric] = pairedBootstrap(values, resamples, seed)
		}
	}
	return out, nil
}

func pairedRows(expected map[string]ManifestRow, r Report) (map[string]QuestionResult, error) {
	if len(r.Failed) != 0 || len(r.Questions) != len(expected) {
		return nil, fmt.Errorf("reteval: arm %q did not score every manifest row", r.Arm)
	}
	rows := make(map[string]QuestionResult, len(expected))
	for _, row := range r.Questions {
		_, duplicate := rows[row.ID]
		if expected[row.ID].ID == "" || duplicate {
			return nil, fmt.Errorf("reteval: unexpected or duplicate row %q in arm %q", row.ID, r.Arm)
		}
		rows[row.ID] = row
	}
	return rows, nil
}

func recallMetrics(row QuestionResult, ks []int) (map[string]float64, error) {
	out := map[string]float64{}
	for _, result := range row.Search {
		prefix := result.Kind + "/" + result.Variant + "/"
		for name, values := range map[string]map[string]float64{"recall": result.Recall, "evidence_recall": result.EvidenceRecall} {
			required := name == "recall" || row.Stratum == "multi" || slices.Contains(row.Slices, "multi-hop")
			if !required && len(values) == 0 {
				continue
			}
			for _, k := range ks {
				key := strconv.Itoa(k)
				value, ok := values[key]
				metric := prefix + name + "@" + key
				_, duplicate := out[metric]
				if !ok || duplicate || value < 0 || value > 1 {
					return nil, fmt.Errorf("reteval: invalid or duplicate %s for row %q", metric, row.ID)
				}
				out[metric] = value
			}
		}
	}
	if len(out) == 0 && row.Stratum != "null" {
		return nil, fmt.Errorf("reteval: row %q is missing retrieval metrics", row.ID)
	}
	return out, nil
}

func documentFamily(source string) string {
	if part, ok := graph.ParseDocumentPart("file", source); ok {
		return part.Base
	}
	return source
}

func familyClusters(rows []ManifestRow, family func(string) string) map[string]string {
	parent := map[string]string{}
	root := func(key string) string {
		for parent[key] != key {
			parent[key] = parent[parent[key]]
			key = parent[key]
		}
		return key
	}
	rowFamilies := map[string]string{}
	for _, row := range rows {
		for _, matches := range row.Anchors {
			source := matches[0].Source
			key := "source:" + family(source)
			if source == "" {
				key = "chunk:" + matches[0].ChunkID
			}
			if _, found := parent[key]; !found {
				parent[key] = key
			}
			if first, found := rowFamilies[row.ID]; found {
				parent[root(key)] = root(first)
			} else {
				rowFamilies[row.ID] = key
			}
		}
	}
	for _, row := range rows {
		if key, found := rowFamilies[row.ID]; found {
			rowFamilies[row.ID] = root(key)
		} else {
			rowFamilies[row.ID] = "row:" + row.ID
		}
	}
	return rowFamilies
}

func pairedBootstrap(values [][]float64, resamples int, seed uint64) PairedStat {
	type cluster struct {
		sum float64
		n   int
	}
	clusters := make([]cluster, len(values))
	stat := PairedStat{Families: len(values)}
	for i, rows := range values {
		for _, v := range rows {
			clusters[i].sum += v
		}
		clusters[i].n = len(rows)
		stat.Mean += clusters[i].sum
		stat.N += clusters[i].n
	}
	stat.Mean /= float64(stat.N)
	rng := rand.New(rand.NewPCG(seed, seed))
	means := make([]float64, resamples)
	for i := range means {
		var sample cluster
		for range clusters {
			c := clusters[rng.IntN(len(clusters))]
			sample.sum += c.sum
			sample.n += c.n
		}
		means[i] = sample.sum / float64(sample.n)
	}
	stat.Lo, stat.Hi = percentileCI(means)
	return stat
}
