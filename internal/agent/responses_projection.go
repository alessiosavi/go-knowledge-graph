package agent

import (
	"encoding/json"
	"fmt"
	"slices"

	"github.com/alessiosavi/go-knowledge-graph/internal/graph"
	"github.com/alessiosavi/go-knowledge-graph/internal/obs"
	"github.com/alessiosavi/go-knowledge-graph/internal/vocabulary"
)

var responseIncludeFields = []string{
	"products.details", "products.features", "products.texts", "products.passage_ids",
	"alternatives", "comparison", "passages", "sources", "as_of", "dropped", "trace", "usage", "tool_calls", "complete",
}

func parseResponseIncludes(fields []string) (map[string]bool, error) {
	includes := make(map[string]bool, len(fields))
	for _, field := range fields {
		if field != "all" && !slices.Contains(responseIncludeFields, field) {
			return nil, fmt.Errorf("unknown include %q", field)
		}
		includes[field] = true
	}
	if includes["all"] {
		for _, field := range responseIncludeFields {
			includes[field] = true
		}
	}
	return includes, nil
}

type responseProduct struct {
	ProductID           string   `json:"product_id"`
	Title               string   `json:"title"`
	RequestedProductIDs []string `json:"requested_product_ids,omitempty"`
	*responseProductDetails
	*responseProductFeatures
	*responseProductTexts
	PassageIDs []string `json:"passage_ids,omitzero"`
}

type responseProductDetails struct {
	ID          string    `json:"id"`
	Store       string    `json:"store"`
	Domain      string    `json:"domain"`
	Brand       string    `json:"brand"`
	Category    string    `json:"category"`
	Subcategory string    `json:"subcategory"`
	ProductType *string   `json:"product_type"`
	Link        string    `json:"link"`
	Commerce    *struct{} `json:"commerce"`
}

type responseProductFeatures struct {
	Features        []graph.ProductEvidence `json:"features"`
	FeaturesOmitted int                     `json:"features_omitted"`
}

type responseProductTexts struct {
	Texts        []answerCardText `json:"texts"`
	TextsOmitted int              `json:"texts_omitted"`
}

type responseResult struct {
	Contract       string            `json:"contract"`
	ID             string            `json:"id"`
	Object         string            `json:"object"`
	CreatedAt      int64             `json:"created_at"`
	Status         string            `json:"status"`
	Domain         string            `json:"domain"`
	ConversationID string            `json:"conversation_id"`
	OutputText     string            `json:"output_text"`
	Products       []responseProduct `json:"products"`
	Warnings       []string          `json:"warnings"`
	Stored         *bool             `json:"stored,omitempty"`
	PreviousID     string            `json:"previous_response_id,omitempty"`

	Alternatives []answerCardData   `json:"alternatives,omitzero"`
	Comparison   **answerComparison `json:"comparison,omitempty"` // A selected nil comparison is JSON null.
	Passages     []answerPassage    `json:"passages,omitzero"`
	Sources      []answerSource     `json:"sources,omitzero"`
	AsOf         *answerAsOf        `json:"as_of,omitempty"`
	Dropped      *answerDropped     `json:"dropped,omitempty"`
	Trace        *answerTrace       `json:"trace,omitempty"`
	Usage        *responseUsage     `json:"usage,omitempty"`
	ToolCalls    []EvidenceItem     `json:"tool_calls,omitzero"`
	Complete     *bool              `json:"complete,omitempty"`
}

func (t *termTurn) projectionSeen(seen *seenIndex) *seenIndex {
	current := *seen
	current.excerpts = make(map[string][]Excerpt, len(t.passages.Chunks))
	for _, passage := range t.passages.Chunks {
		current.addExcerpt(passage.ID, Excerpt{Tool: "get_chunks", Text: passage.Text})
	}
	return &current
}

func (t *termTurn) prepareMarks(marks *markResult) {
	marks.filterProducts(func(id string) bool {
		return t.outcome == vocabulary.Resolved && t.opened(id)
	})
	if t.outcome == vocabulary.Ask {
		// Include verified context for every reading, independent of the
		// markers the model chose to put in its clarification.
		marks.Chunks = nil
		for _, passage := range t.passages.Chunks {
			marks.Chunks = append(marks.Chunks, passage.ID)
		}
	}
}

func (t *termTurn) restrictPassageDocuments(docs map[string]graph.ChunkDocument) {
	for _, passage := range t.passages.Chunks {
		if doc, ok := docs[passage.ID]; ok && doc.DocumentID != passage.DocID {
			delete(docs, passage.ID)
		}
	}
}

func (m *markResult) filterProducts(keep func(string) bool) {
	drop := func(id string) bool {
		if keep(id) {
			return false
		}
		m.NotReturned++
		return true
	}
	m.Products = slices.DeleteFunc(m.Products, drop)
	m.Alternatives = slices.DeleteFunc(m.Alternatives, drop)
}

func responseStatus(answer AnswerResponse) string {
	if answer.Complete {
		return "completed"
	}
	if slices.Contains(answer.Warnings, string(outcomeTruncated)) {
		return "incomplete"
	}
	return "failed"
}

func logAnswerProjection(log *obs.AgentAskLog, answer AnswerResponse, includeAlternatives bool) {
	if !log.Enabled() {
		return
	}
	ids := func(cards []answerCardData) []string {
		out := make([]string, 0, len(cards))
		for _, card := range cards {
			out = append(out, card.ProductID)
		}
		return out
	}
	var alternatives []string
	if includeAlternatives {
		alternatives = ids(answer.Alternatives)
	}
	log.Projection(ids(answer.Products), alternatives, answer.Dropped.markerCount(), answer.Warnings)
}

func logStoredResponseProjection(log *obs.AgentAskLog, rendered json.RawMessage, includeAlternatives bool) {
	if !log.Enabled() {
		return
	}
	// Read the full stored projection so the log has the marker count even
	// when the client did not request the optional dropped field.
	type card struct {
		ProductID string `json:"product_id"`
	}
	var metadata struct {
		Products     []card        `json:"products"`
		Alternatives []card        `json:"alternatives"`
		Dropped      answerDropped `json:"dropped"`
		Warnings     []string      `json:"warnings"`
	}
	if err := json.Unmarshal(rendered, &metadata); err != nil {
		return
	}
	ids := func(cards []card) []string {
		out := make([]string, 0, len(cards))
		for _, card := range cards {
			out = append(out, card.ProductID)
		}
		return out
	}
	var alternatives []string
	if includeAlternatives {
		alternatives = ids(metadata.Alternatives)
	}
	log.Projection(ids(metadata.Products), alternatives, metadata.Dropped.markerCount(), metadata.Warnings)
}

func (d answerDropped) markerCount() int { return d.NotReturned + d.NotFound }

func projectResponse(answer AnswerResponse, id, conversationID string, createdAt int64, requested []string, resolved map[string]string, includes map[string]bool, run responseRunState) responseResult {
	out := responseResult{
		Contract: "gkg-answer/2", ID: id, Object: "agent.response", CreatedAt: createdAt,
		Status: responseStatus(answer), Domain: answer.Domain, ConversationID: conversationID, OutputText: answer.Summary,
		Products: make([]responseProduct, 0, len(answer.Products)), Warnings: answer.Warnings,
	}
	stored := false
	out.Stored = &stored
	if out.Status == "failed" {
		out.OutputText = ""
	}
	if includes["usage"] && run.usage != nil {
		usage := *run.usage
		usage.Steps, usage.ToolCalls = answer.Trace.Steps, run.executed
		out.Usage = &usage
	}
	if includes["tool_calls"] {
		out.ToolCalls = run.calls
	}
	if includes["alternatives"] {
		out.Alternatives = answer.Alternatives
	}
	if includes["comparison"] {
		out.Comparison = &answer.Comparison
	}
	if includes["passages"] {
		out.Passages = answer.Passages
	}
	if includes["sources"] {
		out.Sources = answer.Sources
	}
	if includes["as_of"] {
		out.AsOf = &answer.AsOf
	}
	if includes["dropped"] {
		out.Dropped = &answer.Dropped
	}
	if includes["trace"] {
		out.Trace = &answer.Trace
	}
	if includes["complete"] {
		out.Complete = &answer.Complete
	}

	for _, card := range answer.Products {
		p := responseProduct{ProductID: card.ProductID, Title: card.Title}
		for _, id := range requested {
			if resolved[id] == p.ProductID && !slices.Contains(p.RequestedProductIDs, id) {
				p.RequestedProductIDs = append(p.RequestedProductIDs, id)
			}
		}
		if includes["products.details"] {
			p.responseProductDetails = &responseProductDetails{
				ID: card.ID, Store: card.Store, Domain: card.Domain, Brand: card.Brand, Category: card.Category,
				Subcategory: card.Subcategory, ProductType: card.ProductType, Link: card.Link, Commerce: card.Commerce,
			}
		}
		if includes["products.features"] {
			p.responseProductFeatures = &responseProductFeatures{Features: card.Features, FeaturesOmitted: card.FeaturesOmitted}
		}
		if includes["products.texts"] {
			p.responseProductTexts = &responseProductTexts{Texts: card.Texts, TextsOmitted: card.TextsOmitted}
		}
		if includes["products.passage_ids"] {
			p.PassageIDs = card.PassageIDs
		}
		out.Products = append(out.Products, p)
	}
	return out
}

var responseProductIncludeFields = map[string][]string{
	"products.details":     {"id", "store", "domain", "brand", "category", "subcategory", "product_type", "link", "commerce"},
	"products.features":    {"features", "features_omitted"},
	"products.texts":       {"texts", "texts_omitted"},
	"products.passage_ids": {"passage_ids"},
}

var allResponseIncludes, _ = parseResponseIncludes([]string{"all"})

// projectRenderedResponse selects from the immutable, full JSON snapshot.
// Raw fields preserve the original values and presence of nulls and arrays.
func projectRenderedResponse(rendered json.RawMessage, includes map[string]bool) (any, error) {
	if includes["all"] {
		return rendered, nil
	}
	var out map[string]json.RawMessage
	if err := json.Unmarshal(rendered, &out); err != nil {
		return nil, err
	}
	for _, field := range responseIncludeFields {
		if !includes[field] {
			delete(out, field)
		}
	}
	var products []map[string]json.RawMessage
	if err := json.Unmarshal(out["products"], &products); err != nil {
		return nil, err
	}
	for _, product := range products {
		for include, fields := range responseProductIncludeFields {
			if !includes[include] {
				for _, field := range fields {
					delete(product, field)
				}
			}
		}
	}
	var err error
	out["products"], err = json.Marshal(products)
	return out, err
}
