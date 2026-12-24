package llmusage

import (
	"bytes"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"io"
	"maps"
	"math"
	"slices"
	"sync"
)

// The judge and agent both cap JSON responses at 4 MiB. Keep enough bytes
// for a whole JSON response or one SSE data line, while forwarding all reads.
const observationLimit = 4 << 20

type observedBody struct {
	body          io.ReadCloser
	mu            sync.Mutex
	sse           bool
	streamStarted bool
	observeLimit  func(string)
	raw           []byte
	overflow      bool
	observation   responseObservation
	finish        func(responseObservation) error
	finishErr     error
	finishOnClose bool
}

func (b *observedBody) Read(p []byte) (int, error) {
	n, err := b.body.Read(p)
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.finish != nil {
		if !b.finishOnClose || b.observeLimit != nil {
			b.observe(p[:n])
		}
		if err != nil && !b.finishOnClose {
			if finishErr := b.complete(); finishErr != nil {
				err = finishErr
			}
		}
	}
	return n, err
}

func (b *observedBody) Close() error {
	err := b.body.Close()
	b.mu.Lock()
	defer b.mu.Unlock()
	return errors.Join(err, b.complete())
}

func (b *observedBody) complete() error {
	if b.finish != nil {
		if !b.overflow && len(b.raw) != 0 {
			b.parse(b.sse)
		}
		b.observation.finishStream()
		b.finishErr = b.finish(b.observation)
		b.finish, b.raw = nil, nil
		b.observation = responseObservation{}
	}
	return b.finishErr
}

func (b *observedBody) observe(data []byte) {
	if b.sse && !b.streamStarted && b.observeLimit != nil {
		// A rejected streaming request can receive a JSON error even when
		// the provider omits or mislabels the content type.
		if first := bytes.TrimSpace(data); len(first) > 0 {
			b.streamStarted = true
			b.sse = first[0] != '{'
		}
	}
	if !b.sse {
		b.buffer(data)
		return
	}
	for len(data) > 0 {
		line, rest, hasNewline := bytes.Cut(data, []byte{'\n'})
		b.buffer(line)
		if !hasNewline {
			return
		}
		if !b.overflow {
			b.parse(true)
		}
		b.raw, b.overflow = b.raw[:0], false
		data = rest
	}
}

func (b *observedBody) parse(sse bool) {
	raw := b.raw
	if sse {
		data, ok := bytes.CutPrefix(raw, []byte("data:"))
		if !ok {
			return
		}
		raw = bytes.TrimSpace(data)
		if bytes.Equal(raw, []byte("[DONE]")) {
			return
		}
	}
	b.observation.parse(raw, sse, b.observeLimit)
}

func (b *observedBody) buffer(data []byte) {
	if !b.overflow {
		if len(data) > observationLimit-len(b.raw) {
			b.raw, b.overflow = nil, true
			return
		}
		b.raw = append(b.raw, data...)
	}
}

type tool struct {
	Index int             `json:"index"`
	ID    json.RawMessage `json:"id"` // raw: a malformed id must not cost the frame's usage
	Extra json.RawMessage `json:"extra_content"`
}

type responseWire struct {
	Choices []struct {
		Index   int `json:"index"`
		Message struct {
			Tools []tool `json:"tool_calls"`
		} `json:"message"`
		Delta struct {
			Tools []tool `json:"tool_calls"`
		} `json:"delta"`
	} `json:"choices"`
	Usage TurnUsage       `json:"usage"`
	Error json.RawMessage `json:"error"`
}

// TurnUsage collects the usage fields for a provider response. When decoding
// a stream, carry it forward across frames.
type TurnUsage struct {
	seen     bool
	measured *Usage
}

func (u *TurnUsage) UnmarshalJSON(raw []byte) error {
	// Providers can emit null in frames preceding the usage report.
	if bytes.Equal(raw, []byte("null")) {
		return nil
	}
	if u.seen {
		// Repeated non-null reports could be partial or cumulative.
		u.measured = nil
		return nil
	}
	u.seen = true
	var wire wireUsage
	if jsonv2.Unmarshal(raw, &wire, jsonv2.MatchCaseInsensitiveNames(true), json.MatchCaseSensitiveDelimiter(true)) == nil {
		u.measured = wire.measured()
	}
	return nil
}

// Tokens returns the input and output totals of a single valid usage report.
func (u TurnUsage) Tokens() (input, output int64, ok bool) {
	return u.measured.tokens()
}

type wireUsage struct {
	Prompt     *int64 `json:"prompt_tokens"`
	Completion *int64 `json:"completion_tokens"`
	Total      *int64 `json:"total_tokens"`
	Details    struct {
		Reasoning *int64 `json:"reasoning_tokens"`
	} `json:"completion_tokens_details"`
}

func (u wireUsage) measured() *Usage {
	if u.Prompt == nil {
		return nil
	}
	count := func(n *int64) int64 {
		if n == nil {
			return 0
		}
		return *n
	}
	usage := &Usage{Prompt: count(u.Prompt), Completion: count(u.Completion), Reasoning: count(u.Details.Reasoning), Total: count(u.Total)}
	if usage.Total == 0 && u.Completion == nil {
		return nil
	}
	if _, _, ok := usage.tokens(); !ok {
		return nil
	}
	return usage
}

func (u *Usage) tokens() (input, output int64, ok bool) {
	if u == nil || u.Prompt < 0 || u.Completion < 0 || u.Reasoning < 0 || u.Total < 0 {
		return 0, 0, false
	}
	if u.Total > 0 {
		// Completion may already include reasoning. Either counter exceeding
		// the output derived from total makes the measurement inconsistent.
		output = u.Total - u.Prompt
		if output < max(u.Completion, u.Reasoning) {
			return 0, 0, false
		}
		return u.Prompt, output, true
	}
	// Providers can report zero total alongside a measured completion.
	if u.Completion > math.MaxInt64-u.Reasoning-u.Prompt {
		return 0, 0, false
	}
	return u.Prompt, u.Completion + u.Reasoning, true
}

// streamChoice holds one choice's streamed tool calls: their slots and the
// extra_content assembled for each.
type streamChoice struct {
	slots  ToolCallSlots
	extras []json.RawMessage
}

type responseObservation struct {
	usage       TurnUsage
	toolCalls   int
	signatures  []json.RawMessage
	streamTools map[int]*streamChoice
}

func (o *responseObservation) parse(raw []byte, sse bool, observeLimit func(string)) {
	wire := responseWire{Usage: o.usage}
	err := json.Unmarshal(raw, &wire)
	if observeLimit != nil && len(wire.Error) != 0 {
		if code := rateLimitCode(wire.Error); code != "" {
			observeLimit(code)
		}
	}
	if err != nil {
		return
	}
	o.usage = wire.Usage
	for _, ch := range wire.Choices {
		if sse {
			for _, t := range ch.Delta.Tools {
				if o.streamTools == nil {
					o.streamTools = make(map[int]*streamChoice)
				}
				sc := o.streamTools[ch.Index]
				if sc == nil {
					sc = &streamChoice{}
					o.streamTools[ch.Index] = sc
				}
				var id string
				_ = json.Unmarshal(t.ID, &id) // a non-string id counts as absent
				pos, created := sc.slots.Slot(t.Index, id)
				if created {
					sc.extras = append(sc.extras, nil)
				}
				sc.extras[pos] = mergeExtra(sc.extras[pos], t.Extra)
			}
			continue
		}
		o.toolCalls += len(ch.Message.Tools)
		for _, t := range ch.Message.Tools {
			if nonEmptyExtra(t.Extra) {
				o.signatures = append(o.signatures, t.Extra)
			}
		}
	}
}

func (o *responseObservation) finishStream() {
	for _, choice := range slices.Sorted(maps.Keys(o.streamTools)) {
		extras := o.streamTools[choice].extras
		o.toolCalls += len(extras)
		for _, extra := range extras {
			if json.Valid(extra) && nonEmptyExtra(extra) {
				o.signatures = append(o.signatures, extra)
			}
		}
	}
}

func nonEmptyExtra(raw json.RawMessage) bool {
	raw = bytes.TrimSpace(raw)
	switch {
	case len(raw) == 0, bytes.Equal(raw, []byte("null")), bytes.Equal(raw, []byte(`""`)):
		return false
	case len(raw) < 2:
		return true
	case raw[0] == '{' || raw[0] == '[':
		return len(bytes.TrimSpace(raw[1:len(raw)-1])) != 0
	default:
		return true
	}
}

// Gemini may deliver an extra_content object as JSON string fragments.
func mergeExtra(current, next json.RawMessage) json.RawMessage {
	if !nonEmptyExtra(next) {
		return current
	}
	assembling := len(current) != 0 && !json.Valid(current)
	if next[0] == '"' {
		var fragment string
		_ = json.Unmarshal(next, &fragment)
		start := bytes.TrimSpace([]byte(fragment))
		if assembling || bytes.HasPrefix(start, []byte("{")) || bytes.HasPrefix(start, []byte("[")) {
			next = json.RawMessage(fragment)
		}
	}
	if assembling {
		return append(current, next...)
	}
	return next
}
