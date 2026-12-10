package embed

import (
	"context"
	"fmt"
	"io"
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
		if _, err := f.EmbedChunkBatch(t.Context(), invalid, nil); err == nil {
			t.Fatal("oversized request reached adapter")
		}
	}
	if requests.Load() != 0 {
		t.Fatalf("oversized requests made %d calls", requests.Load())
	}
	results, err := f.EmbedChunkBatch(t.Context(), []string{"ok", "outage", "bad", "limit"}, nil)
	if err != nil || requests.Load() != 1 || len(results) != 4 ||
		len(results[0].Vector) != 2 || !results[1].Transient || !results[2].Permanent || !results[3].Transient {
		t.Fatalf("results = %+v, calls = %d, error = %v", results, requests.Load(), err)
	}
}

func TestChunkBatchReportsHandoffBeforeResponse(t *testing.T) {
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		<-release
		_, _ = io.WriteString(w, `{"results":[{"embedding":[1]}]}`)
	}))
	defer server.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	f := &Furls{productClient: server.Client(), productURL: server.URL, dim: 1}
	handedOff := make(chan struct{}, 1)
	done := make(chan error, 1)
	go func() {
		_, err := f.EmbedChunkBatch(ctx, []string{"fixture only"}, func() {
			handedOff <- struct{}{}
		})
		done <- err
	}()
	select {
	case <-handedOff:
		close(release)
	case <-ctx.Done():
		close(release)
		t.Fatal("no transport handoff while the response was blocked")
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}
