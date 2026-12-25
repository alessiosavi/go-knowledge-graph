package obs

// AgentEngine identifies the answer configuration and the provider model
// reported while an answer was produced.
type AgentEngine struct {
	Digest        string `json:"digest"`
	Build         string `json:"build"`
	PromptsSHA256 string `json:"prompts_sha256"`
	ToolsSHA256   string `json:"tools_sha256"`
	ProviderModel string `json:"provider_model"`
}

// AgentCounts is the request-local summary shared by ask logs and eval rows.
// Only a structured answer projects cards, alternatives and sources.
type AgentCounts struct {
	FirstSearch                      string `json:"first_search"`
	Searches                         int    `json:"searches"`
	ListedProducts                   int    `json:"listed_products"`
	ListedPassages                   int    `json:"listed_passages"`
	ListedOther                      int    `json:"listed_other"`
	ListedUnopenable                 int    `json:"listed_unopenable"`
	ProductSearchesWithoutTitleMatch int    `json:"product_searches_without_title_match"`
	ProductSearchErrors              int    `json:"product_search_errors"`
	OpenedProducts                   int    `json:"opened_products"`
	OpenedPassages                   int    `json:"opened_passages"`
	WithheldEventCards               int    `json:"withheld_event_cards"`
	WithheldUnopenedCards            int    `json:"withheld_unopened_cards"`
	Cards                            *int   `json:"cards,omitempty"`
	Alternatives                     *int   `json:"alternatives,omitempty"`
	Sources                          *int   `json:"sources,omitempty"`
	DroppedMarkers                   int    `json:"dropped_markers"`
	UnknownTools                     int    `json:"unknown_tools"`
	ToolErrors                       int    `json:"tool_errors"`
	RefusedTools                     int    `json:"refused_tools"`
}

func (l *AgentAskLog) AnswerTelemetry(engine AgentEngine, counts AgentCounts) {
	if l.Enabled() {
		l.engine, l.counts = engine, counts
	}
}
