package agent

import (
	"encoding/json"
	"regexp"
)

var providerModelName = regexp.MustCompile(`^[A-Za-z0-9._:/-]{1,80}$`)

func decodeProviderModel(raw json.RawMessage, redact func(string) string) string {
	var model string
	if len(raw) != 0 && json.Unmarshal(raw, &model) == nil && providerModelName.MatchString(model) && redact(model) == model {
		return model
	}
	return ""
}

// Missing metadata is common in usage-only frames and some provider turns.
type reportedModel struct {
	name  string
	mixed bool
}

func (m *reportedModel) observe(model string) {
	if model == "" {
		return
	}
	if m.name == "" {
		m.name = model
	} else if m.name != model {
		m.mixed = true
	}
}

func (m reportedModel) value() string {
	if m.mixed {
		return "mixed"
	}
	if m.name == "" {
		return "unknown"
	}
	return m.name
}
