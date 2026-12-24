// Package evalgate scores saved eval-agent responses offline.
package evalgate

import (
	"encoding/json"
	"errors"
	"strings"

	"github.com/alessiosavi/go-knowledge-graph/internal/conversation"
)

const responseContract = "gkg-answer/2"

// Row is the part of an eval-agent responses record used by the scorer.
// A receipt supplies the set and repeat for each row.
type Row struct {
	ID               string          `json:"id"`
	Arm              string          `json:"arm"`
	Model            string          `json:"model"`
	Manifest         string          `json:"manifest"`
	SnapshotID       string          `json:"snapshot_id"`
	SettingsHash     string          `json:"settings_hash"`
	Route            string          `json:"route"`
	HTTPStatus       int             `json:"http_status"`
	Response         Response        `json:"response"`
	PreCleaningReply string          `json:"pre_cleaning_reply"`
	VisibleEvidence  json.RawMessage `json:"visible_evidence,omitempty"`
	MS               int64           `json:"ms"`
	ErrorClass       string          `json:"error_class"`
	Error            bool            `json:"-"`

	unscoredCards []Card
	history       []conversation.HistoryTurn
}

type Response struct {
	Contract     string    `json:"contract"`
	ID           string    `json:"id"`
	Status       string    `json:"status"`
	Domain       string    `json:"domain,omitempty"`
	OutputText   string    `json:"output_text"`
	Products     []Card    `json:"products"`
	Alternatives []Card    `json:"alternatives"`
	Passages     []Passage `json:"passages"`
	Usage        *Usage    `json:"usage"`
}

type Card struct {
	ProductID  string   `json:"product_id"`
	Title      string   `json:"title"`
	PassageIDs []string `json:"passage_ids"`
}

func (c *Card) UnmarshalJSON(raw []byte) error {
	type card Card
	var decoded card
	wire := struct {
		*card
		ProductID *string `json:"product_id"`
		Title     *string `json:"title"`
	}{card: &decoded}
	if err := json.Unmarshal(raw, &wire); err != nil {
		return err
	}
	if wire.ProductID == nil || wire.Title == nil {
		return errors.New("card requires product_id and title")
	}
	decoded.ProductID, decoded.Title = *wire.ProductID, *wire.Title
	*c = Card(decoded)
	return nil
}

func decodeCards(entries []json.RawMessage) ([]Card, bool) {
	if entries == nil {
		return nil, false
	}
	cards := make([]Card, 0, len(entries))
	malformed := false
	for _, entry := range entries {
		var card Card
		if err := json.Unmarshal(entry, &card); err != nil {
			malformed = true
			continue
		}
		cards = append(cards, card)
	}
	return cards, malformed
}

type Passage struct {
	ChunkID string `json:"chunk_id"`
}

type Usage struct {
	InputTokens  int64 `json:"input_tokens"`
	OutputTokens int64 `json:"output_tokens"`
	TotalTokens  int64 `json:"total_tokens"`
	Steps        int   `json:"steps"`
	ToolCalls    int   `json:"tool_calls"`
	Estimated    bool  `json:"estimated"`
}

type responseUsageWire struct {
	InputTokens  *int64 `json:"input_tokens"`
	OutputTokens *int64 `json:"output_tokens"`
	TotalTokens  *int64 `json:"total_tokens"`
	Steps        *int   `json:"steps"`
	ToolCalls    *int   `json:"tool_calls"`
	Estimated    *bool  `json:"estimated"`
}

func (u *responseUsageWire) decode() *Usage {
	if u == nil || u.InputTokens == nil || u.OutputTokens == nil || u.TotalTokens == nil ||
		u.Steps == nil || u.ToolCalls == nil || u.Estimated == nil ||
		*u.InputTokens < 0 || *u.OutputTokens < 0 || *u.TotalTokens < 0 || *u.Steps < 0 || *u.ToolCalls < 0 {
		return nil
	}
	return &Usage{InputTokens: *u.InputTokens, OutputTokens: *u.OutputTokens, TotalTokens: *u.TotalTokens,
		Steps: *u.Steps, ToolCalls: *u.ToolCalls, Estimated: *u.Estimated}
}

func decodeAskReply(raw json.RawMessage) (string, bool) {
	var body struct {
		Answer *string `json:"answer"`
		Steps  *int    `json:"steps"`
	}
	if json.Unmarshal(raw, &body) != nil || body.Answer == nil || body.Steps == nil || *body.Steps < 0 {
		return "", false
	}
	return *body.Answer, true
}

// DecodeRow distinguishes an unreadable record from an identified answer error.
// Chain rows may hold either HTTP reply shape.
func DecodeRow(raw []byte) (Row, error) {
	var row Row
	var wire struct {
		*Row
		Response         json.RawMessage `json:"response"`
		PreCleaningReply *string         `json:"pre_cleaning_reply"`
	}
	wire.Row = &row
	if err := json.Unmarshal(raw, &wire); err != nil {
		return Row{}, errors.New("invalid eval-agent row JSON or field type")
	}
	if strings.TrimSpace(row.ID) == "" {
		return Row{}, errors.New("eval-agent row has no id")
	}
	if wire.PreCleaningReply != nil {
		row.PreCleaningReply = *wire.PreCleaningReply
	}
	if row.Route == AskRoute {
		text, ok := decodeAskReply(wire.Response)
		row.Error = row.HTTPStatus != 200 || row.ErrorClass != "" || !ok || wire.PreCleaningReply == nil
		if !row.Error {
			row.Response.Status, row.Response.OutputText = "completed", text
		}
		return row, nil
	}

	var response struct {
		*Response
		ID           *string            `json:"id"`
		OutputText   *string            `json:"output_text"`
		Products     []json.RawMessage  `json:"products"`
		Alternatives []json.RawMessage  `json:"alternatives"`
		Usage        *responseUsageWire `json:"usage"`
		Passages     []struct {
			ChunkID *string `json:"chunk_id"`
		} `json:"passages"`
	}
	r := &row.Response
	response.Response = r
	badBody := json.Unmarshal(wire.Response, &response) != nil
	products, badProducts := decodeCards(response.Products)
	alternatives, badAlternatives := decodeCards(response.Alternatives)
	badBody = badBody || badProducts || badAlternatives
	if badBody {
		// Valid cards in a malformed body still need labels.
		row.unscoredCards = append(products, alternatives...)
	} else {
		r.Products, r.Alternatives = products, alternatives
	}
	if response.ID != nil {
		r.ID = *response.ID
	}
	if response.OutputText != nil {
		r.OutputText = *response.OutputText
	}
	badPassage := false
	if response.Passages != nil {
		r.Passages = make([]Passage, 0, len(response.Passages))
		for _, passage := range response.Passages {
			if passage.ChunkID == nil {
				badPassage = true
				continue
			}
			r.Passages = append(r.Passages, Passage{ChunkID: *passage.ChunkID})
		}
	}
	r.Usage = response.Usage.decode()
	row.Error = row.Route != ResponsesRoute || row.HTTPStatus != 200 || row.ErrorClass != "" || badBody || badPassage || wire.PreCleaningReply == nil ||
		r.Contract != responseContract || r.Status != "completed" || response.ID == nil || response.OutputText == nil ||
		r.Products == nil || r.Alternatives == nil || r.Passages == nil || r.Usage == nil
	return row, nil
}
