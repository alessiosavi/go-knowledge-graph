package main

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func TestStubDelaysAnswerUntilCanceled(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const budget = 20 * time.Second
		ctx, cancel := context.WithTimeout(t.Context(), budget)
		defer cancel()
		body := `{"messages":[{"role":"user","content":"edge-check answer timeout"}]}`
		req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
		recorder := httptest.NewRecorder()
		start := time.Now()
		completions(recorder, req)
		if time.Since(start) != budget || recorder.Body.Len() != 0 {
			t.Fatalf("stub returned after %s with %d response bytes, want cancellation without a completion", time.Since(start), recorder.Body.Len())
		}
	})
}

// The Responses route (v2) sends one user message that ends with the question
// after the "New question:" line (internal/agent/response_prompt.go); v1 sends
// the question alone. Both must hold the completion until the deadline.
func TestStubDelaysFramedAnswerUntilCanceled(t *testing.T) {
	framed := "Conversation so far (reference only)\n\nNew question:\nedge-check answer timeout"
	synctest.Test(t, func(t *testing.T) {
		const budget = 20 * time.Second
		ctx, cancel := context.WithTimeout(t.Context(), budget)
		defer cancel()
		body, _ := json.Marshal(map[string]any{"messages": []map[string]string{{"role": "user", "content": framed}}})
		req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/v1/chat/completions", strings.NewReader(string(body)))
		recorder := httptest.NewRecorder()
		start := time.Now()
		completions(recorder, req)
		if time.Since(start) != budget || recorder.Body.Len() != 0 {
			t.Fatalf("stub returned after %s with %d response bytes, want cancellation without a completion", time.Since(start), recorder.Body.Len())
		}
	})
}

func TestStubTimeoutTriggerNeedsQuestionLast(t *testing.T) {
	for content, want := range map[string]bool{
		"edge-check answer timeout": true,
		"Conversation so far (reference only)\n\nNew question:\nedge-check answer timeout": true,
		"please edge-check answer timeout":                                                 false,
		"edge-check answer timeout\n\nNew question:\nFind evidence":                        false,
	} {
		if got := delaysCompletion(content); got != want {
			t.Errorf("delaysCompletion(%q) = %v, want %v", content, got, want)
		}
	}
}

func TestStubStreamsSeparatedFrames(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(completions))
	defer srv.Close()
	res, err := http.Post(srv.URL+"/v1/chat/completions", "application/json", strings.NewReader(`{"stream":true}`))
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	scan := bufio.NewScanner(res.Body)
	var times []time.Time
	var last string
	for scan.Scan() {
		if line := scan.Text(); strings.HasPrefix(line, "data:") {
			times = append(times, time.Now())
			last = line
			if strings.Contains(line, "tool_calls") {
				t.Error("stub must never call tools")
			}
		}
	}
	if scan.Err() != nil || len(times) < 3 || last != "data: [DONE]" {
		t.Fatal("missing completion frames")
	}
	for i := 1; i < len(times); i++ {
		if times[i].Sub(times[i-1]) < 200*time.Millisecond {
			t.Error("frames were buffered or not separated by 200ms")
		}
	}
	res2, err := http.Post(srv.URL+"/v1/chat/completions", "application/json", strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	defer res2.Body.Close()
	data, _ := io.ReadAll(res2.Body)
	var body struct {
		Choices []struct {
			Message struct {
				Content   string
				ToolCalls []any `json:"tool_calls"`
			}
		}
	}
	if json.Unmarshal(data, &body) != nil || len(body.Choices) != 1 || body.Choices[0].Message.Content == "" || len(body.Choices[0].Message.ToolCalls) != 0 {
		t.Fatal("expected one OpenAI completion without tools")
	}
}

func TestStubHoldsRenewalStream(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(completions))
	defer srv.Close()
	res, err := http.Post(srv.URL+"/v1/chat/completions", "application/json", strings.NewReader(`{"stream":true,"messages":[{"role":"user","content":"edge-check held renewal"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	scan := bufio.NewScanner(res.Body)
	var start time.Time
	frames := 0
	for scan.Scan() {
		if strings.HasPrefix(scan.Text(), "data:") {
			frames++
			if frames == 1 {
				start = time.Now() // measure the hold from the first frame
			}
			if frames == 2 {
				break
			}
		}
	}
	// The stub holds 12 s; allow 1 s of scheduling jitter on loaded runners.
	if frames < 2 || time.Since(start) < 11*time.Second {
		t.Fatal("renewal stream must stay open after the first frame for 12 seconds")
	}
}
