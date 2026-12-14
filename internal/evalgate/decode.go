// Package evalgate scores saved eval-agent responses offline.
package evalgate

import (
	"encoding/json"
	"errors"
	"strings"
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
}

type Response struct {
	Contract     string    `json:"contract"`
	ID           string    `json:"id"`
	Status       string    `json:"status"`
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

// DecodeRow distinguishes an unreadable record from an identified answer error.
// Fixed and chain rows share the same response contract.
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
	var response struct {
		*Response
		OutputText *string            `json:"output_text"`
		Usage      *responseUsageWire `json:"usage"`
	}
	response.Response = &row.Response
	badBody := json.Unmarshal(wire.Response, &response) != nil
	if badBody {
		// A partial decode can leave valid-looking cards before the bad field.
		row.Response.Products, row.Response.Alternatives = nil, nil
	}
	if response.OutputText != nil {
		row.Response.OutputText = *response.OutputText
	}
	row.Response.Usage = response.Usage.decode()
	r := row.Response
	row.Error = row.Route != "responses" || row.HTTPStatus != 200 || row.ErrorClass != "" || badBody || wire.PreCleaningReply == nil ||
		r.Contract != responseContract || r.Status != "completed" || response.OutputText == nil ||
		r.Products == nil || r.Alternatives == nil || r.Passages == nil || r.Usage == nil
	return row, nil
}
