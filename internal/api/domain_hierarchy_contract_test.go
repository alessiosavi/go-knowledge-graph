package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/alessiosavi/go-knowledge-graph/internal/config"
	"github.com/alessiosavi/go-knowledge-graph/internal/graph"
)

// hierarchyMemoryStore simulates the admin store port and can refuse a
// publication without discarding the previously committed view.
type hierarchyMemoryStore struct {
	graphStore
	domains   map[string]graph.DomainCount
	parentErr error
}

func (s *hierarchyMemoryStore) CreateDomain(_ context.Context, slug, name, parent string) (graph.DomainOp, error) {
	if name == "" {
		name = slug
	}
	s.domains[slug] = graph.DomainCount{ID: slug, Name: name, Parent: parent}
	return graph.DomainOp{OpID: "create-" + slug, State: "completed"}, nil
}

func (s *hierarchyMemoryStore) SetDomainParent(_ context.Context, slug, parent string) (graph.DomainOp, error) {
	if s.parentErr != nil {
		return graph.DomainOp{}, s.parentErr
	}
	row := s.domains[slug]
	row.Parent = parent
	s.domains[slug] = row
	return graph.DomainOp{OpID: "parent-" + slug, State: "completed"}, nil
}

func (s *hierarchyMemoryStore) ListDomains(context.Context) ([]graph.DomainCount, error) {
	var rows []graph.DomainCount
	for _, row := range s.domains {
		for slug, member := range s.domains {
			if member.Parent == row.ID {
				row.Children = append(row.Children, slug)
			}
		}
		slices.Sort(row.Children)
		rows = append(rows, row)
	}
	slices.SortFunc(rows, func(a, b graph.DomainCount) int { return strings.Compare(a.ID, b.ID) })
	return rows, nil
}

func TestDomainHierarchyOperatorContract(t *testing.T) {
	store := &hierarchyMemoryStore{domains: map[string]graph.DomainCount{}}
	server := NewServer(config.Config{}, nil, nil)
	server.store = store
	h := server.Handler()
	request := func(method, path, input string, status int) []byte {
		t.Helper()
		r := httptest.NewRequest(method, path, strings.NewReader(input))
		r.RemoteAddr = "127.0.0.1:5000"
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != status {
			t.Fatalf("%s %s: status=%d body=%s, want %d", method, path, w.Code, w.Body, status)
		}
		return w.Body.Bytes()
	}
	create := "/v1/admin/domains/create"
	parent := "/v1/admin/domains/parent"
	request("POST", create, `{"domain":"root","name":"Root"}`, http.StatusCreated)
	request("POST", create, `{"domain":"leaf"}`, http.StatusCreated)
	list := func() []graph.DomainCount {
		t.Helper()
		var rows []graph.DomainCount
		if err := json.Unmarshal(request("GET", "/v1/domains", "", http.StatusOK), &rows); err != nil || len(rows) != 2 {
			t.Fatalf("list: %+v %v", rows, err)
		}
		return rows
	}
	store.parentErr = graph.ErrDomainBusy
	request("POST", parent, `{"domain":"leaf","parent":"root"}`, http.StatusConflict)
	rows := list()
	if rows[0].Parent != "" || len(rows[1].Children) != 0 {
		t.Fatalf("refused link changed listing: %+v", rows)
	}
	store.parentErr = nil
	request("POST", parent, `{"domain":"leaf","parent":"root"}`, http.StatusOK)
	rows = list()
	if rows[0].Parent != "root" || !slices.Equal(rows[1].Children, []string{"leaf"}) {
		t.Fatalf("linked listing: %+v", rows)
	}
	request("POST", parent, `{"domain":"leaf","parent":""}`, http.StatusOK)
	rows = list()
	if rows[0].Parent != "" || len(rows[1].Children) != 0 {
		t.Fatalf("clear changed listing to %+v", rows)
	}
}
