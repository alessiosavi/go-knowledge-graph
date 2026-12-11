package embed

import (
	"io"
	"net/http"
	"strings"
	"testing"
)

type countedQueryTransport func(*http.Request) (*http.Response, error)

func (f countedQueryTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestOneQueryProviderRequestOnRetryableEntry(t *testing.T) {
	requests := 0
	transport := countedQueryTransport(func(*http.Request) (*http.Response, error) {
		requests++
		body := `{"results":[{"error_code":"RATE_LIMITED"}]}`
		if requests > 1 {
			body = `{"results":[{"embedding":[1]}]}`
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
	})
	emb := &Furls{queryClient: &http.Client{Transport: transport}, queryURL: "https://fixture.invalid/query", dim: 1}
	_, _ = emb.EmbedQuery(t.Context(), "a shared query")
	if requests != 1 {
		t.Fatalf("one logical EmbedQuery call made %d HTTP requests", requests)
	}
}

func TestOpenAIQueryDoesNotReplayRedirectedRequest(t *testing.T) {
	requests := 0
	transport := countedQueryTransport(func(*http.Request) (*http.Response, error) {
		requests++
		if requests == 1 {
			return &http.Response{
				StatusCode: http.StatusTemporaryRedirect,
				Header:     http.Header{"Location": []string{"https://fixture.invalid/another-endpoint"}},
				Body:       http.NoBody,
			}, nil
		}
		return &http.Response{
			StatusCode: 200,
			Body:       io.NopCloser(strings.NewReader(`{"data":[{"index":0,"embedding":[1]}]}`)),
		}, nil
	})
	emb := &OpenAI{client: &http.Client{Transport: transport}, baseURL: "https://fixture.invalid", dim: 1}
	_, _ = emb.EmbedQuery(t.Context(), "a shared query")
	if requests != 1 {
		t.Fatalf("one logical query made %d transport requests", requests)
	}
}
