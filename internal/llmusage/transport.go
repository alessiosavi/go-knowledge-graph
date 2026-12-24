package llmusage

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"
)

type idKey struct{}

// WithID tags an item or ask for the duration of its provider requests.
func WithID(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, idKey{}, id)
}

func requestID(ctx context.Context) string {
	id, _ := ctx.Value(idKey{}).(string)
	return id
}

// Usage is the provider-reported token usage of a metered request.
type Usage struct {
	Prompt     int64 `json:"prompt"`
	Completion int64 `json:"completion"`
	Reasoning  int64 `json:"reasoning"`
	Total      int64 `json:"total"`
}

// CallIDKey selects the identifier field in calls JSON.
type CallIDKey string

const (
	ItemIDKey CallIDKey = "item_id"
	AskIDKey  CallIDKey = "ask_id"
)

// Call is the safe, request-ordered telemetry for one provider attempt.
type Call struct {
	AskID           string `json:"ask_id,omitempty"`
	ItemID          string `json:"item_id,omitempty"`
	Host            string `json:"host"`
	Status          int    `json:"status"`
	LatencyMS       int64  `json:"latency_ms"`
	Stream          bool   `json:"stream"`
	Tools           bool   `json:"tools"`
	ResponseFormat  string `json:"response_format"`
	ToolCalls       int    `json:"tool_calls"`
	SignatureIn     bool   `json:"signature_in"`
	SignatureEchoed *bool  `json:"signature_echoed"`
	Usage           *Usage `json:"usage"`
}

// Transport meters one LLM host (including its port, if present).
// Calls for different IDs can run concurrently. Keep each ID's turns sequential
// so that its previous call has finished before checking for an echoed signature.
type Transport struct {
	base      *http.Transport
	ledger    *Ledger
	host      string
	callIDKey CallIDKey
	stopOn429 bool
	mu        sync.Mutex
	logs      map[string]*callLog
}

type callLog struct {
	calls      []Call
	signatures []json.RawMessage
}

// NewTransport clones the standard transport and configures the calls ID key.
func NewTransport(ledger *Ledger, host string, callIDKey CallIDKey) (*Transport, error) {
	base, ok := http.DefaultTransport.(*http.Transport)
	if !ok || ledger == nil || host == "" {
		return nil, errors.New("eval transport needs the standard HTTP transport, a ledger and an LLM host")
	}
	if callIDKey != ItemIDKey && callIDKey != AskIDKey {
		return nil, errors.New("eval transport calls ID key must be item_id or ask_id")
	}
	return &Transport{base: base.Clone(), ledger: ledger, host: host, callIDKey: callIDKey, logs: make(map[string]*callLog)}, nil
}

// StopOnRateLimit enables the shared evaluation stop before the transport is used.
func (t *Transport) StopOnRateLimit() { t.stopOn429 = true }

// CloseIdleConnections releases the underlying transport's idle connections.
func (t *Transport) CloseIdleConnections() { t.base.CloseIdleConnections() }

// TakeCalls returns and clears the calls for a completed item or ask. Close
// all its response bodies before collecting it.
func (t *Transport) TakeCalls(id string) []Call {
	t.mu.Lock()
	defer t.mu.Unlock()
	if log := t.logs[id]; log != nil {
		delete(t.logs, id)
		return log.calls
	}
	return []Call{}
}

func (t *Transport) RoundTrip(req *http.Request) (*http.Response, error) {
	if !strings.EqualFold(req.URL.Host, t.host) {
		return t.base.RoundTrip(req)
	}
	started := time.Now()
	id := requestID(req.Context())
	body, readErr := readRequest(req.Body)
	meta := requestMetadata(body)
	call := Call{Host: t.host, Stream: meta.Stream, Tools: len(meta.Tools) != 0, ResponseFormat: meta.ResponseFormat.Type}
	if t.callIDKey == AskIDKey {
		call.AskID = id
	} else {
		call.ItemID = id
	}
	if id == "" {
		return nil, stopLedger(errors.Join(ErrLedger, errors.New("metered request is missing an item or ask ID")))
	}
	log, index := t.begin(id, &call, meta.signatures())
	record := func(signatures []json.RawMessage) {
		call.LatencyMS = time.Since(started).Milliseconds()
		t.mu.Lock()
		defer t.mu.Unlock()
		log.calls[index] = call
		if index == len(log.calls)-1 {
			log.signatures = signatures
		}
	}
	if readErr != nil {
		record(nil)
		return nil, readErr
	}
	if t.stopOn429 {
		if err := meta.checkOutputLimit(t.ledger.header.OutputCeiling); err != nil {
			record(nil)
			return nil, stopLedger(err)
		}
	}
	reserve, err := t.ledger.reserve(req.Context(), id, int64(len(body)))
	if err != nil {
		record(nil)
		return nil, err
	}
	send := req.Clone(req.Context())
	if req.Body != nil && req.Body != http.NoBody {
		send.Body = io.NopCloser(bytes.NewReader(body))
		// Each body replay needs its own reservation. http.Client redirects
		// can still replay via GetBody on the original request.
		send.GetBody = nil
	}
	if err := admitDispatch(req.Context()); err != nil {
		record(nil)
		return nil, err
	}
	resp, err := t.base.RoundTrip(send)
	if err != nil {
		record(nil)
		return nil, errors.Join(err, t.ledger.settle(req.Context(), reserve, nil))
	}
	call.Status = resp.StatusCode
	var observeLimit func(string)
	if t.stopOn429 {
		observeLimit = func(code string) { latchRateLimit(req, resp, "llm", code) }
		if resp.StatusCode == http.StatusTooManyRequests {
			observeLimit("")
		}
	}
	mediaType, _, _ := strings.Cut(resp.Header.Get("Content-Type"), ";")
	isSSE := strings.EqualFold(strings.TrimSpace(mediaType), "text/event-stream") ||
		(meta.Stream && resp.StatusCode >= 200 && resp.StatusCode < 300 && !strings.EqualFold(strings.TrimSpace(mediaType), "application/json"))
	resp.Body = &observedBody{
		body:         resp.Body,
		sse:          isSSE,
		observeLimit: observeLimit,
		finish: func(observation responseObservation) error {
			call.Usage = observation.usage.measured
			call.ToolCalls = observation.toolCalls
			call.SignatureIn = len(observation.signatures) != 0
			record(observation.signatures)
			return t.ledger.settle(req.Context(), reserve, call.Usage)
		},
	}
	return resp, nil
}

func readRequest(body io.ReadCloser) ([]byte, error) {
	if body == nil || body == http.NoBody {
		return nil, nil
	}
	defer body.Close()
	return io.ReadAll(body)
}

func (t *Transport) begin(id string, call *Call, echoed []json.RawMessage) (*callLog, int) {
	t.mu.Lock()
	defer t.mu.Unlock()
	log := t.logs[id]
	if log == nil {
		log = &callLog{}
		t.logs[id] = log
	}
	if len(log.signatures) != 0 {
		allEchoed := signaturesMatch(log.signatures, echoed)
		call.SignatureEchoed = &allEchoed
	}
	log.signatures = nil
	index := len(log.calls)
	log.calls = append(log.calls, *call)
	return log, index
}

func signaturesMatch(previous, echoed []json.RawMessage) bool {
	counts := make(map[string]int, len(echoed))
	for _, raw := range echoed {
		counts[string(raw)]++
	}
	for _, raw := range previous {
		key := string(raw)
		if counts[key] == 0 {
			return false
		}
		counts[key]--
	}
	return true
}

type requestMeta struct {
	MaxTokens           json.RawMessage   `json:"max_tokens"`
	MaxCompletionTokens json.RawMessage   `json:"max_completion_tokens"`
	Stream              bool              `json:"stream"`
	Tools               []json.RawMessage `json:"tools"`
	ResponseFormat      struct {
		Type string `json:"type"`
	} `json:"response_format"`
	Messages []struct {
		Role      string `json:"role"`
		ToolCalls []tool `json:"tool_calls"`
	} `json:"messages"`
}

func requestMetadata(raw []byte) requestMeta {
	var m requestMeta
	_ = json.Unmarshal(raw, &m)
	return m
}

func (m requestMeta) checkOutputLimit(ceiling int64) error {
	if len(m.MaxTokens) == 0 && len(m.MaxCompletionTokens) == 0 {
		return fmt.Errorf("eval paid request output limit: set max_tokens or max_completion_tokens at or below output_ceiling_tokens (%d)", ceiling)
	}
	for name, raw := range map[string]json.RawMessage{"max_tokens": m.MaxTokens, "max_completion_tokens": m.MaxCompletionTokens} {
		if len(raw) == 0 {
			continue
		}
		var limit int64
		if err := json.Unmarshal(raw, &limit); err != nil || limit <= 0 || limit > ceiling {
			return fmt.Errorf("eval paid request output limit: %s must be a positive integer at or below output_ceiling_tokens (%d)", name, ceiling)
		}
	}
	return nil
}

func (m requestMeta) signatures() []json.RawMessage {
	var extras []json.RawMessage
	for _, msg := range m.Messages {
		if msg.Role == "assistant" {
			for _, t := range msg.ToolCalls {
				if nonEmptyExtra(t.Extra) {
					extras = append(extras, t.Extra)
				}
			}
		}
	}
	return extras
}
