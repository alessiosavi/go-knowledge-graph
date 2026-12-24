package llmusage

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
)

func newEmbeddingLedger(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "embeddings.jsonl")
	if err := os.WriteFile(path, nil, 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestEmbeddingTransportSharedCap(t *testing.T) {
	resetLedgerStop(t)
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()

	path := newEmbeddingLedger(t)
	transports := make([]*EmbeddingTransport, 2)
	for i, runID := range []string{"one", "two"} {
		var err error
		transports[i], err = OpenEmbeddingTransport(t.Context(), path, "0.000003", "1", runID, false)
		if err != nil {
			t.Fatal(err)
		}
		defer transports[i].Close()
	}
	start := make(chan struct{})
	var wg sync.WaitGroup
	results := make(chan error, len(transports))
	for _, transport := range transports {
		wg.Go(func() {
			<-start
			req, err := http.NewRequestWithContext(WithEmbeddingBytes(t.Context(), 3), "POST", server.URL, bytes.NewReader([]byte("{}")))
			if err == nil {
				var resp *http.Response
				resp, err = transport.RoundTrip(req)
				if resp != nil {
					_ = resp.Body.Close()
				}
			}
			results <- err
		})
	}
	close(start)
	wg.Wait()
	close(results)
	refused := 0
	for err := range results {
		if errors.Is(err, ErrEmbeddingCap) {
			refused++
		} else if err != nil {
			t.Fatal(err)
		}
	}
	raw, err := os.ReadFile(path)
	if err != nil || calls.Load() != 1 || refused != 1 || bytes.Count(raw, []byte("\n")) != 2 {
		t.Fatalf("calls=%d refusals=%d ledger=%s (%v)", calls.Load(), refused, raw, err)
	}
}

func TestEmbeddingTransportRecordsFailedSendAndNextAttempt(t *testing.T) {
	resetLedgerStop(t)
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if calls.Add(1) == 1 {
			conn, _, err := http.NewResponseController(w).Hijack()
			if err != nil {
				t.Error(err)
				return
			}
			_ = conn.Close()
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	path := newEmbeddingLedger(t)
	transport, err := OpenEmbeddingTransport(t.Context(), path, "0.000006", "1", "fixture", true)
	if err != nil {
		t.Fatal(err)
	}
	defer transport.Close()
	for i := range 2 {
		ctx := WithEmbeddingBytes(WithID(t.Context(), "question"), 3)
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, server.URL, bytes.NewReader([]byte("{}")))
		if err != nil {
			t.Fatal(err)
		}
		resp, err := transport.RoundTrip(req)
		if i == 0 && !errors.Is(err, io.EOF) || i == 1 && (err != nil || resp.StatusCode != http.StatusNoContent) {
			t.Fatalf("attempt %d: response %v error %v", i+1, resp, err)
		}
		if resp != nil {
			_ = resp.Body.Close()
		}
	}
	raw, err := os.ReadFile(path)
	if err != nil || calls.Load() != 2 || bytes.Count(raw, []byte("\n")) != 4 ||
		!bytes.Contains(raw, []byte(`"status":0,"reservation":1`)) ||
		!bytes.Contains(raw, []byte(`"status":204,"reservation":3`)) {
		t.Fatalf("calls=%d ledger=%s (%v)", calls.Load(), raw, err)
	}
}
