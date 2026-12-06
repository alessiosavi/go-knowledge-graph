package ingest

import (
	"context"
	"fmt"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/alessiosavi/go-knowledge-graph/internal/extract"
	"github.com/alessiosavi/go-knowledge-graph/internal/graph"
	"github.com/alessiosavi/go-knowledge-graph/internal/graph/graphtest"
	"github.com/alessiosavi/go-knowledge-graph/internal/obs"
)

const stickyRejectionText = "Kelmora Atelier makes the Dravin coat in Veylo."

func TestWrittenFactWinnersUseInputIndices(t *testing.T) {
	first := graph.FactUpsert{HeadKey: "dravin coat", Rel: "made_by", TailKey: "kelmora atelier", Confidence: 0.6}
	second := graph.FactUpsert{HeadKey: "dravin coat", Rel: "made_in", TailKey: "veylo", Confidence: 0.9}
	winningOccurrence := first
	winningOccurrence.Confidence = 0.9
	facts := []graph.FactUpsert{first, second, winningOccurrence}
	if got := writtenFactWinners(facts, []int{2}); !slices.Equal(got, []int{1}) {
		t.Errorf("written winner indices = %v, want [1]", got)
	}
}

type stickyRejectionExtractor struct {
	extract.Mock
	rejectedScore float64
}

func (p *stickyRejectionExtractor) Extract(_ context.Context, req extract.Request) ([]extract.ChunkResult, error) {
	if len(req.Chunks) != 1 || req.Chunks[0].Text != stickyRejectionText {
		return nil, fmt.Errorf("expected one catalogue chunk, got %v", req.Chunks)
	}
	names := []string{"Kelmora Atelier", "Dravin coat", "Veylo"}
	labels := []string{"organization", "product", "location"}
	result := extract.ChunkResult{ChunkID: req.Chunks[0].ID}
	for i, name := range names {
		start := strings.Index(stickyRejectionText, name)
		result.Mentions = append(result.Mentions, extract.Mention{
			Text: name, Label: labels[i], Start: start, End: start + len(name), Score: 0.9,
		})
	}
	result.Candidates = []extract.Candidate{
		{Head: 1, Tail: 2, Label: "made_in", Score: p.rejectedScore},
		{Head: 1, Tail: 0, Label: "made_by", Score: 0.9},
	}
	return []extract.ChunkResult{result}, nil
}

type stickyRejectionJudge struct {
	calls  []string
	refute bool
}

func (j *stickyRejectionJudge) VerifyFact(_ context.Context, fact FactInput) (Verdict, error) {
	j.calls = append(j.calls, fact.Rel)
	if j.refute && fact.Rel == "made_in" {
		return Verdict{Status: "refuted", Reason: "the text does not establish a place of manufacture"}, nil
	}
	return Verdict{Status: "confirmed"}, nil
}

func (j *stickyRejectionJudge) VerifyPayload(ctx context.Context, p JudgePayload, _ string) (Verdict, error) {
	fact, err := DecodeJudgeInput(p.Bytes)
	if err != nil {
		return Verdict{}, err
	}
	return j.VerifyFact(ctx, fact)
}

type stickyRejectionStore struct {
	*spoolStore
	written []string
}

func (s *stickyRejectionStore) UpsertExtractionOpts(_ context.Context, _, _, _ string, _ []graph.EntityUpsert, facts []graph.FactUpsert, opt graph.WriteOptions) error {
	var suppressed []int
	for _, i := range graph.FactWinnerIndices(facts) {
		fact := facts[i]
		if fact.Rel == "made_in" {
			suppressed = append(suppressed, i)
			continue
		}
		if (opt.FactsAsCandidates || opt.StoreJudgeInput) && len(fact.JudgeInput) == 0 {
			return graph.ErrMissingJudgeInput
		}
		s.written = append(s.written, fact.Rel)
	}
	if opt.SuppressedFactIndices != nil {
		*opt.SuppressedFactIndices = suppressed
	}
	return nil
}

func (*stickyRejectionStore) SetFactJudge(context.Context, string, string, string, string, string, string) error {
	return nil
}

func (*stickyRejectionStore) PromoteCandidate(context.Context, string, string, string) (bool, error) {
	return true, nil
}

func (*stickyRejectionStore) ApplyStoredFactVerdict(context.Context, graph.StoredFactRef, string, string, string, graph.StoredFactVerdictOptions) (bool, error) {
	return true, nil
}

func TestPipelineUsesCommittedFactsAfterStickySuppression(t *testing.T) {
	for _, mode := range []struct {
		name           string
		confirm, store bool
	}{
		{name: "direct"},
		{name: "require_confirmation", confirm: true},
		{name: "stored_inputs", store: true},
	} {
		t.Run(mode.name, func(t *testing.T) {
			p, spool := spoolPipeline(t)
			st := &stickyRejectionStore{spoolStore: spool}
			p.store = st
			p.prov = &stickyRejectionExtractor{rejectedScore: 0.9}
			p.cfg.Judge.Mode, p.cfg.Judge.StoreInputs = "all", mode.store
			p.SetWriteMode(WriteMode{RequireConfirmation: mode.confirm})
			j := &stickyRejectionJudge{}
			if err := p.SetJudge(j); err != nil {
				t.Fatal(err)
			}
			metrics := obs.New()
			p.SetMetrics(metrics)

			res := submitSpool(t, p, Input{Kind: "text", Source: "catalogue", Text: stickyRejectionText})
			if err := p.Process(t.Context(), res.DocumentID); err != nil {
				t.Fatal(err)
			}
			want := []string{"made_by"}
			if !slices.Equal(st.written, want) || !slices.Equal(j.calls, want) {
				t.Errorf("written=%v judged=%v, want %v for both", st.written, j.calls, want)
			}
			rec := httptest.NewRecorder()
			metrics.Handler().ServeHTTP(rec, httptest.NewRequest("GET", "/metrics", nil))
			for _, line := range []string{"facts_total 1", "gkg_sticky_rejections_total 1"} {
				if !strings.Contains(rec.Body.String(), "\n"+line+"\n") {
					t.Errorf("metrics missing %q", line)
				}
			}
		})
	}
}

func TestStickyRejectionsSurviveForcedRepush(t *testing.T) {
	st := graphtest.Store(t)
	p, _ := spoolPipeline(t)
	p.store = st
	provider := &stickyRejectionExtractor{rejectedScore: 0.9}
	p.prov = provider
	p.cfg.Ingest.StoreFloor = 0.5
	p.cfg.Judge.Mode = "all"
	j := &stickyRejectionJudge{refute: true}
	if err := p.SetJudge(j); err != nil {
		t.Fatal(err)
	}
	in := Input{Kind: "text", Source: fmt.Sprintf("catalogue/%s/%d", t.Name(), time.Now().UnixNano()), Text: stickyRejectionText}
	var docID string
	t.Cleanup(func() {
		if docID != "" {
			if err := st.DeleteDocument(context.Background(), docID); err != nil {
				t.Error(err)
			}
		}
	})
	read := func(t *testing.T, query string) []map[string]any {
		t.Helper()
		res, err := st.RunReadQuery(t.Context(), query, map[string]any{"doc": docID}, 0)
		if err != nil {
			t.Fatal(err)
		}
		return res.Rows
	}
	const auditQuery = "MATCH (rf:RejectedFact {doc_id: $doc}) RETURN properties(rf) AS audit"
	var originalAudit []map[string]any
	for _, step := range []struct {
		name  string
		score float64
		calls []string
	}{
		{"initial", 0.9, []string{"made_in", "made_by"}},
		{"same_text", 0.9, []string{"made_by"}},
		{"below_floor", 0.1, []string{"made_by"}},
		{"above_floor", 0.9, []string{"made_by"}},
	} {
		if !t.Run(step.name, func(t *testing.T) {
			provider.rejectedScore = step.score
			j.calls = nil
			res := submitSpool(t, p, in)
			if res.Noop {
				t.Fatal("submission was a no-op")
			}
			if !in.Force {
				docID = res.DocumentID
			} else if res.DocumentID != docID {
				t.Fatalf("forced submission changed doc ID: got %s, want %s", res.DocumentID, docID)
			}
			if err := p.Process(t.Context(), docID); err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(j.calls, step.calls) {
				t.Errorf("judge calls = %v, want %v", j.calls, step.calls)
			}
			edges := read(t, "MATCH (:Entity)-[r]->(:Entity) WHERE r.doc_id = $doc RETURN type(r) AS rel, r.judge AS verdict")
			if want := []map[string]any{{"rel": "made_by", "verdict": "confirmed"}}; !reflect.DeepEqual(edges, want) {
				t.Errorf("live edges = %v, want %v", edges, want)
			}
			audit := read(t, auditQuery)
			if !in.Force {
				if len(audit) != 1 || audit[0]["audit"].(map[string]any)["judge_verdict"] != "refuted" {
					t.Fatalf("initial rejection = %v, want one refuted audit", audit)
				}
				originalAudit = audit
			} else if !reflect.DeepEqual(audit, originalAudit) {
				t.Errorf("audit changed from %v to %v", originalAudit, audit)
			}
		}) {
			return
		}
		in.Force = true
		j.refute = false // A fresh judge call would now revive the fact.
	}
}
