package llmusage

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"
)

var (
	ErrEmbeddingCap    = fmt.Errorf("embed_cap: %w", ErrLedgerStop)
	ErrEmbeddingLedger = errors.New("eval embedding ledger")
)

type embeddingBytesKey struct{}

// WithEmbeddingBytes supplies the unencoded query text size to the meter.
func WithEmbeddingBytes(ctx context.Context, size int) context.Context {
	return context.WithValue(ctx, embeddingBytesKey{}, size)
}

// EmbeddingTransport accounts for concurrent query requests.
type EmbeddingTransport struct {
	mu        sync.Mutex
	file      *os.File
	path      string
	info      os.FileInfo
	cap       decimal
	price     decimal
	runID     string
	stopOn429 bool
}

type embeddingRow struct {
	Timestamp   time.Time `json:"ts"`
	RunID       string    `json:"run_id"`
	ID          string    `json:"id,omitempty"`
	Texts       int       `json:"texts"`
	Bytes       *int      `json:"bytes"`
	Estimated   *decimal  `json:"estimated_usd"`
	Status      *int      `json:"status"`
	Reservation int       `json:"reservation,omitempty"` // Line number, set only for a settlement.
}

// OpenEmbeddingTransport opens the optional shared ledger and validates its
// history before any send. The ledger may not alias an already-open run file.
func OpenEmbeddingTransport(ctx context.Context, path, capUSD, priceUSD, runID string, stopOn429 bool, distinctFrom ...os.FileInfo) (*EmbeddingTransport, error) {
	t := &EmbeddingTransport{runID: runID, stopOn429: stopOn429}
	if path == "" {
		return t, nil
	}
	if t.cap.UnmarshalJSON([]byte(capUSD)) != nil || t.price.UnmarshalJSON([]byte(priceUSD)) != nil || runID == "" {
		return nil, fmt.Errorf("%w: invalid embedding cap, price or run ID", ErrEmbeddingLedger)
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_RDWR, 0)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrEmbeddingLedger, err)
	}
	t.file, t.path = f, path
	info, err := f.Stat()
	if err == nil && (!info.Mode().IsRegular() || info.Mode().Perm() != 0600) {
		err = errors.New("embedding ledger must be a regular file with mode 0600")
	}
	for _, other := range distinctFrom {
		if err == nil && os.SameFile(info, other) {
			err = errors.New("embedding ledger aliases another run file")
		}
	}
	if err == nil {
		t.info = info
		err = withLedgerLock(ctx, &t.mu, f, func() error {
			if err := ctx.Err(); err != nil {
				return err
			}
			// A concurrent opener can see a file before its creator syncs
			// the directory. Require durability for either opener.
			if err := SyncParentDir(path); err != nil {
				return err
			}
			_, _, err := t.replay()
			return err
		})
	}
	if err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("%w: %w", ErrEmbeddingLedger, err)
	}
	return t, nil
}

func (t *EmbeddingTransport) Close() error {
	if t.file == nil {
		return nil
	}
	return t.file.Close()
}

func (t *EmbeddingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	sent := false
	defer func() {
		if !sent && req.Body != nil {
			_ = req.Body.Close()
		}
	}()
	if err := checkLedger(); err != nil {
		return nil, err
	}
	if err := req.Context().Err(); err != nil {
		return nil, err
	}
	var row embeddingRow
	if t.file != nil {
		size, ok := req.Context().Value(embeddingBytesKey{}).(int)
		if !ok || size < 0 {
			return nil, stopLedger(fmt.Errorf("%w: missing query text size", ErrEmbeddingLedger))
		}
		estimated := &decimal{new(big.Rat).Mul(t.price.Rat, big.NewRat(int64(size), 1_000_000))}
		row = embeddingRow{Timestamp: time.Now().UTC(), RunID: t.runID, ID: requestID(req.Context()),
			Texts: 1, Bytes: &size, Estimated: estimated}
		if err := t.reserve(req.Context(), &row); err != nil {
			if stopped := checkLedger(); stopped != nil {
				return nil, stopped
			}
			return nil, stopLedgerUnlessCanceled(req.Context(), fmt.Errorf("%w: reserve: %w", ErrEmbeddingLedger, err))
		}
	} else if err := admitDispatch(req.Context()); err != nil {
		return nil, err
	}
	sent = true
	resp, err := http.DefaultTransport.RoundTrip(req)
	status := 0
	if resp != nil {
		status = resp.StatusCode
	}
	settle := func() error {
		if t.file == nil {
			return nil
		}
		row.Status = &status
		if err := withLedgerLock(req.Context(), &t.mu, t.file, func() error { return t.append(row) }); err != nil {
			return stopLedgerUnlessCanceled(req.Context(), fmt.Errorf("%w: settle: %w", ErrEmbeddingLedger, err))
		}
		return nil
	}
	if resp == nil {
		return nil, errors.Join(err, settle())
	}
	observeLimit := t.EmbeddingRateLimitObserver(req, resp)
	if observeLimit != nil && status == http.StatusTooManyRequests {
		observeLimit("")
	}
	if t.file != nil || observeLimit != nil {
		mediaType, _, _ := strings.Cut(resp.Header.Get("Content-Type"), ";")
		resp.Body = &observedBody{
			body: resp.Body, sse: strings.EqualFold(strings.TrimSpace(mediaType), "text/event-stream"),
			observeLimit: observeLimit, finishOnClose: true,
			finish: func(responseObservation) error { return settle() },
		}
	}
	return resp, err
}

func (t *EmbeddingTransport) reserve(ctx context.Context, row *embeddingRow) error {
	return withLedgerLock(ctx, &t.mu, t.file, func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := checkLedger(); err != nil {
			return err
		}
		total, lastLine, err := t.replay()
		if err != nil {
			return err
		}
		if total.Add(total, row.Estimated.Rat).Cmp(t.cap.Rat) > 0 {
			return stopLedger(ErrEmbeddingCap)
		}
		if err := t.append(*row); err != nil {
			return err
		}
		row.Reservation = lastLine + 1
		return admitDispatch(ctx)
	})
}

func (t *EmbeddingTransport) append(row embeddingRow) error {
	raw, err := json.Marshal(row)
	if err != nil {
		return err
	}
	return appendLedgerLine(t.file, append(raw, '\n'))
}

func (t *EmbeddingTransport) replay() (*big.Rat, int, error) {
	info, err := os.Stat(t.path)
	if err != nil {
		return nil, 0, err
	}
	if !os.SameFile(info, t.info) || info.Mode().Perm() != 0600 {
		return nil, 0, errors.New("embedding ledger was replaced or its permissions changed")
	}
	if _, err := t.file.Seek(0, io.SeekStart); err != nil {
		return nil, 0, err
	}
	r := bufio.NewReader(t.file)
	total := new(big.Rat)
	pending := make(map[int]embeddingRow)
	for n := 1; ; n++ {
		line, err := r.ReadBytes('\n')
		if err == io.EOF && len(line) == 0 {
			return total, n - 1, nil
		}
		if err != nil {
			return nil, 0, fmt.Errorf("line %d: read incomplete embedding ledger row: %w", n, err)
		}
		var row embeddingRow
		if json.Unmarshal(line, &row) != nil || !validTime(row.Timestamp) || row.RunID == "" ||
			row.Texts != 1 || row.Bytes == nil || *row.Bytes < 0 || row.Estimated == nil {
			return nil, 0, fmt.Errorf("line %d: invalid embedding ledger row", n)
		}
		if row.Status == nil && row.Reservation == 0 {
			total.Add(total, row.Estimated.Rat)
			pending[n] = row
			continue
		}
		reserved, ok := pending[row.Reservation]
		if !ok || row.Status == nil || (*row.Status != 0 && (*row.Status < 100 || *row.Status > 599)) ||
			row.RunID != reserved.RunID || row.ID != reserved.ID || *row.Bytes != *reserved.Bytes ||
			row.Estimated.Cmp(reserved.Estimated.Rat) != 0 {
			return nil, 0, fmt.Errorf("line %d: invalid embedding settlement", n)
		}
		delete(pending, row.Reservation)
	}
}
