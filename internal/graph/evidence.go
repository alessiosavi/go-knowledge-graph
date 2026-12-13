package graph

// EvidenceRequest bounds an on-demand neighbourhood. Each edge must be
// backed by an eligible passage in the same scope and time window.
type EvidenceRequest struct {
	Entities, Passages []string
	Scope              Scope
	Window             DateWindow
	Hops, Limit        int
}

type EvidenceEdge struct {
	From, To  string
	Type      string
	Passage   ChunkSearchRow
	Hop       int
	Confirmed bool
}
