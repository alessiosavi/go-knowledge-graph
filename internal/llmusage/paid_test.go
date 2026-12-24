package llmusage

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const testHoldEmbeddingLedger = "GKG_TEST_HOLD_EMBEDDING_LEDGER"

func TestMain(m *testing.M) {
	path := os.Getenv(testHoldEmbeddingLedger)
	if path == "" {
		os.Exit(m.Run())
	}
	if len(os.Args) != 2 || os.Args[1] != "-test.run=^$" {
		os.Exit(2)
	}
	f, err := os.Open(path)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	if err := LockOutput(f); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	fmt.Println("locked")
	_, err = io.Copy(io.Discard, os.Stdin)
	if err := errors.Join(err, f.Close()); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	os.Exit(0)
}

func TestPaidRequestOutputLimit(t *testing.T) {
	for _, tc := range []struct {
		body     string
		wantSend bool
	}{
		{`{"max_tokens":40}`, false},
		{`{"max_completion_tokens":40}`, false},
		{`{}`, false},
		{`{"max_tokens":10,"max_completion_tokens":40}`, false},
		{`{"max_tokens":"10"}`, false},
		{`{"max_tokens":10}`, true},
		{`{"max_completion_tokens":10}`, true},
	} {
		t.Run(tc.body, func(t *testing.T) {
			run := testRun(t, 2)
			l := openRun(t, run)
			var sends atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				sends.Add(1)
				io.WriteString(w, `{"usage":{"prompt_tokens":10,"completion_tokens":9,"total_tokens":19}}`)
			}))
			defer srv.Close()
			tr, err := NewTransport(l, strings.TrimPrefix(srv.URL, "http://"), AskIDKey)
			if err != nil {
				t.Fatal(err)
			}
			defer tr.CloseIdleConnections()
			tr.StopOnRateLimit()
			req, err := http.NewRequestWithContext(WithID(t.Context(), "one"), "POST", srv.URL, strings.NewReader(tc.body))
			if err != nil {
				t.Fatal(err)
			}
			resp, err := tr.RoundTrip(req)
			if resp != nil {
				_, _ = io.Copy(io.Discard, resp.Body)
				_ = resp.Body.Close()
			}
			if tc.wantSend {
				if err != nil || sends.Load() != 1 {
					t.Fatalf("bounded request sends=%d err=%v", sends.Load(), err)
				}
			} else if err == nil || !strings.Contains(err.Error(), "output_ceiling_tokens") || sends.Load() != 0 ||
				len(ledgerRows(t, run.Path, "reserve")) != 0 {
				t.Fatalf("unsafe request sends=%d err=%v", sends.Load(), err)
			}
		})
	}
}

func TestPaidBodyRateLimits(t *testing.T) {
	for _, tc := range []struct {
		name, mediaType, body, code string
		status                      int
		requestStream               bool
	}{
		{"sse-type", "text/event-stream", "data: {\"error\":{\"type\":\"RATE_LIMIT_EXCEEDED\"}}\n\n", "rate_limit_exceeded", 200, true},
		{"json-stream-request", "text/plain", `{"error":{"type":"Rate_Limited"}}`, "rate_limited", 200, true},
		{"json-numeric", "application/json", `{"error":{"code":429,"status":500}}`, "429", 503, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run := testRun(t, 2)
			l := openRun(t, run)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", tc.mediaType)
				w.WriteHeader(tc.status)
				io.WriteString(w, tc.body)
			}))
			defer srv.Close()
			tr, err := NewTransport(l, strings.TrimPrefix(srv.URL, "http://"), AskIDKey)
			if err != nil {
				t.Fatal(err)
			}
			defer tr.CloseIdleConnections()
			tr.StopOnRateLimit()
			body := fmt.Sprintf(`{"max_tokens":10,"stream":%t}`, tc.requestStream)
			req, err := http.NewRequestWithContext(WithID(t.Context(), "one"), "POST", srv.URL, strings.NewReader(body))
			if err != nil {
				t.Fatal(err)
			}
			resp, err := tr.RoundTrip(req)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := io.Copy(io.Discard, resp.Body); err != nil {
				t.Error(err)
			}
			if err := resp.Body.Close(); err != nil {
				t.Error(err)
			}
			var stop *RateLimitStop
			if err := l.Check(); !errors.As(err, &stop) || stop.Code != tc.code || stop.Status != tc.status {
				t.Fatalf("stop = %+v (%v)", stop, err)
			}
		})
	}
}

func TestReviewCanceledEmbeddingWaitsForFlock(t *testing.T) {
	resetLedgerStop(t)
	path := newEmbeddingLedger(t)
	tr, err := OpenEmbeddingTransport(t.Context(), path, "1", "1", "review", true)
	if err != nil {
		t.Fatal(err)
	}
	defer tr.Close()
	childCtx, stopChild := context.WithTimeout(t.Context(), 5*time.Second)
	defer stopChild()
	child := exec.CommandContext(childCtx, os.Args[0], "-test.run=^$")
	child.Env = append(os.Environ(), testHoldEmbeddingLedger+"="+path)
	child.Stderr = os.Stderr
	stdin, err := child.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := child.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = stdin.Close()
		if err := child.Wait(); err != nil {
			t.Errorf("ledger lock holder: %v", err)
		}
	}()
	if line, err := bufio.NewReader(stdout).ReadString('\n'); err != nil || line != "locked\n" {
		t.Fatalf("ledger lock holder: %q, %v", line, err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	req, err := http.NewRequestWithContext(WithEmbeddingBytes(ctx, 1), "POST", "http://127.0.0.1:1", bytes.NewBufferString("x"))
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { _, err := tr.RoundTrip(req); done <- err }()
	waitForBlockedEmbedding(t, done)
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) || checkLedger() != nil {
			t.Fatalf("canceled wait poisoned admission: err=%v, gate=%v", err, checkLedger())
		}
	case <-time.After(100 * time.Millisecond):
		t.Fatal("canceled embedding is still blocked on the ledger flock, so JoinEval cannot finish")
	}
	if raw, err := os.ReadFile(path); err != nil || len(raw) != 0 {
		t.Fatalf("canceled reservation wrote a row: %q, %v", raw, err)
	}
}

func waitForBlockedEmbedding(t *testing.T, done <-chan error) {
	t.Helper()
	select {
	case err := <-done:
		t.Fatalf("embedding exited before blocking: %v", err)
	case <-time.After(25 * time.Millisecond):
	}
}

func TestReviewEmbeddingSendsAfterLatchWhileReserving(t *testing.T) {
	resetLedgerStop(t)
	path := newEmbeddingLedger(t)
	tr, err := OpenEmbeddingTransport(t.Context(), path, "1", "1", "review", true)
	if err != nil {
		t.Fatal(err)
	}
	defer tr.Close()
	other, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	if err := LockOutput(other); err != nil {
		t.Fatal(err)
	}
	defer unlockFile(other)
	var sends atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sends.Add(1)
		w.WriteHeader(200)
	}))
	defer srv.Close()
	req, err := http.NewRequestWithContext(WithEmbeddingBytes(t.Context(), 1), "POST", srv.URL, bytes.NewBufferString("x"))
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		resp, err := tr.RoundTrip(req)
		if resp != nil {
			_ = resp.Body.Close()
		}
		done <- err
	}()
	waitForBlockedEmbedding(t, done)
	latchRateLimit(req, &http.Response{StatusCode: 429}, "llm", "")
	if err := unlockFile(other); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if sends.Load() != 0 {
			t.Fatalf("embedding reached wire %d times after 429 latch while waiting on reservation: %v", sends.Load(), err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("embedding did not complete after unlock")
	}
}

func TestRetryAfterHint(t *testing.T) {
	const date = "Wed, 21 Oct 2026 07:28:00 GMT"
	for header, want := range map[string]string{
		"": "", "120": "120", date: date, "-5": "", "try later: account 42": "", "12 s": "",
	} {
		if got := retryAfterHint(header); got != want {
			t.Errorf("retryAfterHint(%q) = %q, want %q", header, got, want)
		}
	}
}
