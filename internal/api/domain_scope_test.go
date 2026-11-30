package api

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/alessiosavi/go-knowledge-graph/internal/config"
	"github.com/alessiosavi/go-knowledge-graph/internal/graph"
	"github.com/alessiosavi/go-knowledge-graph/internal/graph/graphtest"
)

func TestRESTDomainScope(t *testing.T) {
	f := graphtest.DomainScope(t)
	h := apiHandler(t, config.Config{}, f.Store, nil)
	search := func(t *testing.T, kind, slug string) *httptest.ResponseRecorder {
		t.Helper()
		body := fmt.Sprintf(`{"query":%q,"kind":%q}`, f.Word, kind)
		if slug != "" {
			body = fmt.Sprintf(`{"query":%q,"kind":%q,"domain":%q}`, f.Word, kind, slug)
		}
		return doJSON(t, h, http.MethodPost, "/v1/search", body)
	}
	documents := func(t *testing.T, slug string) *httptest.ResponseRecorder {
		t.Helper()
		path := "/v1/documents"
		if slug != "" {
			path += "?domain=" + slug
		}
		return doJSON(t, h, http.MethodGet, path, "")
	}
	exactSearch := search(t, "auto", f.First).Body.String()
	exactDocuments := documents(t, f.First).Body.String()
	f.Link()

	for _, tc := range []struct {
		name, slug string
		want       []string
	}{
		{"parent", f.Parent, []string{f.Parent, f.First, f.Second}},
		{"child", f.First, []string{f.First}},
		{"omitted", "", []string{f.Parent, f.First, f.Second, f.Other}},
		{"unknown", f.Unknown, nil},
		{"known-empty", f.Empty, nil},
		{"invalid", "BAD", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, kind := range []string{"chunk", "entity", "auto", "documents"} {
				t.Run(kind, func(t *testing.T) {
					counts := map[string]int{}
					var rr *httptest.ResponseRecorder
					if kind == "documents" {
						rr = documents(t, tc.slug)
					} else {
						rr = search(t, kind, tc.slug)
					}
					if tc.name == "invalid" {
						if got := decode[errorBody](t, rr); rr.Code != 400 || got.Error != "invalid_request" || got.Detail != "invalid domain slug" {
							t.Fatalf("HTTP %d: %s", rr.Code, rr.Body.String())
						}
						return
					}
					if rr.Code != 200 {
						t.Fatalf("HTTP %d: %s", rr.Code, rr.Body.String())
					}
					perDomain := 1
					if kind == "documents" {
						for _, doc := range decode[documentsResponse](t, rr).Documents {
							if tc.slug != "" || f.Documents[doc.Domain] == doc.ID {
								counts[doc.Domain]++
							}
						}
					} else {
						if kind == "auto" {
							perDomain = 2
						}
						for _, hit := range decode[searchResponse](t, rr).Hits {
							counts[hit.Domain]++
						}
					}
					if len(counts) != len(tc.want) {
						t.Fatalf("domains = %v, want %v", counts, tc.want)
					}
					for _, slug := range tc.want {
						if counts[slug] != perDomain {
							t.Fatalf("domains = %v, want %d hits for %s", counts, perDomain, slug)
						}
					}
				})
			}
		})
	}
	if got := search(t, "auto", f.First).Body.String(); got != exactSearch {
		t.Fatalf("child search bytes changed after linking: %s -> %s", exactSearch, got)
	}
	if got := documents(t, f.First).Body.String(); got != exactDocuments {
		t.Fatalf("child documents bytes changed after linking: %s -> %s", exactDocuments, got)
	}
}

type failingScopeStore struct {
	graphStore
	resolutions []string
}

func (s *failingScopeStore) ResolveScope(_ context.Context, slug string) (graph.Scope, error) {
	s.resolutions = append(s.resolutions, slug)
	return graph.Scope{}, graph.ErrQueryTimeout
}

func TestRESTSearchShortcutsBeforeScopeResolution(t *testing.T) {
	store := &failingScopeStore{}
	h := (&Server{store: store}).Handler()
	for _, body := range []string{
		`{"query":"!" ,"domain":"parent"}`,
		`{"query":"!","domain":"parent","kind":"chunk"}`,
		`{"query":"!","domain":"parent","kind":"entity"}`,
	} {
		rr := doJSON(t, h, http.MethodPost, "/v1/search", body)
		if rr.Code != 200 || rr.Body.String() != "{\"hits\":[]}\n" {
			t.Fatalf("HTTP %d: %q", rr.Code, rr.Body.String())
		}
	}
	if len(store.resolutions) != 0 {
		t.Fatalf("punctuation search resolved %v", store.resolutions)
	}
	for _, tc := range []struct{ method, path, body string }{
		{http.MethodPost, "/v1/search", `{"query":"word","domain":"parent"}`},
		{http.MethodGet, "/v1/documents?domain=parent", ""},
	} {
		rr := doJSON(t, h, tc.method, tc.path, tc.body)
		if rr.Code != 504 || decode[errorBody](t, rr).Error != "query_timeout" {
			t.Errorf("%s: HTTP %d: %s", tc.path, rr.Code, rr.Body.String())
		}
	}
	if fmt.Sprint(store.resolutions) != "[parent parent]" {
		t.Fatalf("resolved domains = %v, want once per request", store.resolutions)
	}
}
