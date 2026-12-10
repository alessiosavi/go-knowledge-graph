package obs

import "github.com/prometheus/client_golang/prometheus"

type chunkVectorMetrics struct {
	coverage                   *prometheus.GaugeVec
	failures, tokens, refusals prometheus.Counter
	underfills                 prometheus.Counter
	possibleUnapprovedDispatch prometheus.Counter
}

func newChunkVectorMetrics(reg *prometheus.Registry) chunkVectorMetrics {
	m := chunkVectorMetrics{
		coverage: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "gkg_chunk_vector_coverage",
			Help: "Counts of eligible, embedded, pending and parked chunks in the approved domains.",
		}, []string{"status"}),
		failures: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "gkg_chunk_vector_failures_total", Help: "Chunk embedding inputs that failed in the adapter.",
		}),
		tokens: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "gkg_chunk_vector_embedded_tokens_estimate_total", Help: "Estimated input tokens for successful provider entries, including replayed entries.",
		}),
		refusals: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "gkg_chunk_vector_admission_refusals_total", Help: "Chunk vector allocations refused by memory admission.",
		}),
		possibleUnapprovedDispatch: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "gkg_chunk_vector_possible_unapproved_dispatch_total",
			Help: "Document dispatches whose approval epoch changed around outbound handoff.",
		}),
		underfills: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "gkg_chunk_vector_underfills_total", Help: "Dense reads yielding fewer eligible chunks than requested.",
		}),
	}
	reg.MustRegister(m.coverage, m.failures, m.tokens, m.refusals, m.underfills, m.possibleUnapprovedDispatch)
	return m
}

func (m *Metrics) ChunkVectorCoverage(eligible, embedded, pending, parked int) {
	m.chunkVectors.coverage.WithLabelValues("eligible").Set(float64(eligible))
	m.chunkVectors.coverage.WithLabelValues("embedded").Set(float64(embedded))
	m.chunkVectors.coverage.WithLabelValues("pending").Set(float64(pending))
	m.chunkVectors.coverage.WithLabelValues("parked").Set(float64(parked))
}

func (m *Metrics) ChunkVectorBatch(failed, tokens int) {
	m.chunkVectors.failures.Add(float64(failed))
	m.chunkVectors.tokens.Add(float64(tokens))
}

func (m *Metrics) ChunkVectorAdmissionRefused() { m.chunkVectors.refusals.Inc() }
func (m *Metrics) ChunkVectorUnderfill()        { m.chunkVectors.underfills.Inc() }

func (m *Metrics) ChunkVectorPossibleUnapprovedDispatch() {
	m.chunkVectors.possibleUnapprovedDispatch.Inc()
}
