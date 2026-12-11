package embed

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestFurlsChunkBatchClassifiesEntriesAndBoundsRequests(t *testing.T) {
	var requests atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		fmt.Fprintf(w, `{"results":[{"id":%q,"error_code":"UPSTREAM_ERROR"},{"id":%q,"embedding":[1,2]},
		  {"id":%q,"error_code":"INVALID_INPUT"},{"id":%q,"error_code":"RATE_LIMITED"}]}`,
			furlsTestEntryID("outage"), furlsTestEntryID("ok"), furlsTestEntryID("bad"), furlsTestEntryID("limit"))
	}))
	defer ts.Close()
	f := NewFurls(furlsConfig(ts.URL))
	limits := f.ChunkBatchLimits()
	full := strings.Repeat("x", limits.InputBytes)
	for _, invalid := range [][]string{{full + "x"}, {full, full, full, full, full}, make([]string, 33)} {
		if _, err := f.EmbedChunkBatch(t.Context(), invalid); err == nil {
			t.Fatal("oversized request reached adapter")
		}
	}
	if requests.Load() != 0 {
		t.Fatalf("oversized requests made %d calls", requests.Load())
	}
	results, err := f.EmbedChunkBatch(t.Context(), []string{"ok", "outage", "bad", "limit"})
	if err != nil || requests.Load() != 1 || len(results) != 4 ||
		len(results[0].Vector) != 2 || !results[1].Transient || !results[2].Permanent || !results[3].Transient {
		t.Fatalf("results = %+v, calls = %d, error = %v", results, requests.Load(), err)
	}
}

func TestFurlsChunkHTTPRejectionUsesStructuredEvidence(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		structured bool
	}{
		{name: "unknown", body: `{"error":"validation failed"}`},
		{name: "unmatched", body: `{"results":[{"id":"other","error_code":"INVALID_INPUT"}]}`},
		{name: "structured", body: fmt.Sprintf(`{"results":[{"id":%q,"error_code":"INPUT_TOO_LONG"},{"id":%q,"embedding":[1,2]}]}`, furlsTestEntryID("bad"), furlsTestEntryID("ok")), structured: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Retry-After", "75")
				w.WriteHeader(http.StatusUnprocessableEntity)
				_, _ = fmt.Fprint(w, tc.body)
			}))
			defer server.Close()
			f := NewFurls(furlsConfig(server.URL))
			results, err := f.EmbedChunkBatch(t.Context(), []string{"bad", "unknown", "ok"})
			var status HTTPError
			if !errors.Is(err, ErrInputRejected) || !errors.As(err, &status) || status.RetryAfter != 75*time.Second {
				t.Fatalf("results = %+v, want 75s Retry-After with rejection, got %v", results, err)
			}
			if tc.structured {
				if len(results) != 3 || !results[0].Permanent || !results[1].Transient || len(results[2].Vector) != 2 {
					t.Fatalf("structured results = %+v, %v", results, err)
				}
				return
			}
			if len(results) != 0 {
				t.Fatalf("ambiguous response results = %+v, error = %+v", results, err)
			}
		})
	}
}
