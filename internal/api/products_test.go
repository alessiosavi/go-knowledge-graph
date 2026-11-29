package api

import (
	"context"
	"net/http"
	"testing"

	"github.com/alessiosavi/go-knowledge-graph/internal/graph"
)

type productPathReadStore struct {
	graphStore
	called bool
}

func (s *productPathReadStore) GetProduct(context.Context, graph.ProductLookup) (graph.ProductDetail, error) {
	s.called = true
	return graph.ProductDetail{Product: graph.Product{ProductID: "example.test:1"}}, nil
}

func TestProductPathRejectsSourceID(t *testing.T) {
	store := &productPathReadStore{}
	handler := (&Server{store: store}).Handler()
	response := do(t, handler, http.MethodGet, "/v1/products/example.test:1", nil, nil)

	if response.Code != http.StatusNotFound || store.called {
		t.Fatalf("got HTTP %d, store called: %t, body: %s", response.Code, store.called, response.Body)
	}
	want := errorBody{Error: "store_error", Detail: "read products: " + graph.ErrNotFound.Error()}
	if body := decode[errorBody](t, response); body != want {
		t.Fatalf("got error body %+v, want %+v", body, want)
	}
}
