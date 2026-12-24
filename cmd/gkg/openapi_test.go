package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/alessiosavi/go-knowledge-graph/docs"
	"github.com/alessiosavi/go-knowledge-graph/internal/config"
	"github.com/alessiosavi/go-knowledge-graph/internal/llmauth"
	"github.com/alessiosavi/go-knowledge-graph/internal/obs"
	"go.yaml.in/yaml/v4"
)

func TestRemovedAgentRoutesReturnNotFound(t *testing.T) {
	cfg := config.Config{}
	cfg.Server.APIKey = "test-key"
	h := newAPIServer(nil, cfg, nil, nil, nil, obs.New()).Handler()
	for _, path := range []string{"/v1/agent/answer", "/v1/agent/ask/stream"} {
		t.Run(path, func(t *testing.T) {
			for _, bearer := range []string{"", "Bearer test-key"} {
				r := httptest.NewRequest(http.MethodPost, path, nil)
				r.Header.Set("Authorization", bearer)
				rr := httptest.NewRecorder()
				h.ServeHTTP(rr, r)
				unknown := httptest.NewRequest(http.MethodPost, "/v1/agent/unknown", nil)
				unknown.Header.Set("Authorization", bearer)
				want := httptest.NewRecorder()
				h.ServeHTTP(want, unknown)
				if bearer != "" && want.Code != http.StatusNotFound {
					t.Fatalf("authenticated unknown path status=%d, want 404", want.Code)
				}
				if rr.Code != want.Code || rr.Body.String() != want.Body.String() {
					t.Errorf("authenticated=%v got %d %q, want %d %q", bearer != "", rr.Code, rr.Body, want.Code, want.Body)
				}
			}
		})
	}
}

func TestAgentStatusOmitsRemovedRouteUsage(t *testing.T) {
	h := newAPIServer(nil, config.Config{}, nil, nil, nil, obs.New()).Handler()
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/v1/agent/status", nil))
	var status map[string]json.RawMessage
	if rr.Code != http.StatusOK || json.Unmarshal(rr.Body.Bytes(), &status) != nil {
		t.Fatalf("status=%d body=%s", rr.Code, rr.Body)
	}
	for _, key := range []string{"deprecated_routes", "deprecated_routes_error"} {
		if _, ok := status[key]; ok {
			t.Errorf("status contains %s", key)
		}
	}
}

// TestOpenAPIRoutes covers the production wiring (including conditional metrics
// and the unconditional agent mounts), not a second list of expected routes.
func TestOpenAPIRoutes(t *testing.T) {
	s := newAPIServer(nil, config.Config{}, nil, nil, nil, obs.New())
	// Build the actual mux too, so conflicting/invalid registrations fail here.
	_ = s.Handler()
	if findings := openAPIRouteFindings(s.RoutePatterns(), docs.OpenAPI); len(findings) != 0 {
		t.Fatalf("OpenAPI drift:\n%s", strings.Join(findings, "\n"))
	}
}

func TestOpenAPIAgentAuthErrors(t *testing.T) {
	type media struct {
		Examples map[string]struct{ Value struct{ Error string } }
		Events   map[string]struct {
			Properties map[string]struct{ Enum []string }
		} `yaml:"x-sse-events"`
	}
	var spec struct {
		Paths map[string]struct {
			Post struct {
				Responses map[string]struct{ Content map[string]media }
			}
		}
	}
	if err := yaml.Unmarshal(docs.OpenAPI, &spec); err != nil {
		t.Fatal(err)
	}
	ask := spec.Paths["/v1/agent/ask"].Post.Responses
	if _, ok := ask["406"]; !ok {
		t.Error("ask operation is missing 406")
	}
	eventKinds := ask["200"].Content["text/event-stream"].Events["error"].Properties["error"].Enum
	for _, kind := range []string{llmauth.PermanentClass, llmauth.TransientClass} {
		if ask["502"].Content["application/json"].Examples[kind].Value.Error != kind {
			t.Errorf("ask JSON 502 lacks an example for %s", kind)
		}
		if !slices.Contains(eventKinds, kind) {
			t.Errorf("SSE error kinds %q omit %s", eventKinds, kind)
		}
	}
}

func TestOpenAPIReadVisibility(t *testing.T) {
	var spec struct {
		Paths map[string]struct {
			Get struct{ Parameters []struct{ Name, In string } }
		}
		Components struct {
			Schemas map[string]struct{ Properties map[string]yaml.Node }
		}
	}
	if err := yaml.Unmarshal(docs.OpenAPI, &spec); err != nil {
		t.Fatal(err)
	}
	queryParams := map[string]bool{}
	for _, p := range spec.Paths["/v1/entities/{id}"].Get.Parameters {
		if p.In == "query" {
			queryParams[p.Name] = true
		}
	}
	for _, field := range []string{"include_unverified", "confirmed_only"} {
		if !queryParams[field] {
			t.Errorf("entity %s query parameter missing", field)
		}
	}
	for schema, fields := range map[string][]string{
		"TraverseRequest":  {"include_unverified", "include_low_confidence", "confirmed_only"},
		"Entity":           {"hidden", "unverified_ignored"},
		"TraverseResponse": {"hidden", "unverified_ignored"},
		"Fact":             {"unverified", "judge"}, "Edge": {"unverified", "judge"},
		"HiddenCounts": {"unclear", "unjudged", "rejected"},
		"Document":     {"domain"}, "SearchRequest": {"domain"}, "Hit": {"domain"}, "AgentQuestion": {"domain"}, "DomainCount": {"id", "name", "documents", "products", "products_bound", "parent", "children"},
	} {
		for _, field := range fields {
			if _, ok := spec.Components.Schemas[schema].Properties[field]; !ok {
				t.Errorf("%s.%s missing", schema, field)
			}
		}
	}
}

func TestOpenAPIEntityDomains(t *testing.T) {
	var spec struct {
		Components struct {
			Schemas map[string]struct {
				Required   []string
				Properties map[string]struct{ Type, Description string }
			}
		}
	}
	if err := yaml.Unmarshal(docs.OpenAPI, &spec); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"Entity", "EntityRef"} {
		schema := spec.Components.Schemas[name]
		field, ok := schema.Properties["domain"]
		if !ok || field.Type != "string" || field.Description == "" {
			t.Errorf("%s.domain = %+v, want a documented string property", name, field)
		}
		if !slices.Contains(schema.Required, "domain") {
			t.Errorf("%s.domain must be required: REST always emits it", name)
		}
	}
}

func openAPIRouteFindings(patterns []string, data []byte) []string {
	type operation struct {
		Tags      []string             `yaml:"tags"`
		Responses map[string]yaml.Node `yaml:"responses"`
	}
	var spec struct {
		OpenAPI string                          `yaml:"openapi"`
		Paths   map[string]map[string]yaml.Node `yaml:"paths"`
	}
	if err := yaml.Unmarshal(data, &spec); err != nil {
		return []string{fmt.Sprintf("parse spec: %v", err)}
	}
	if spec.OpenAPI != "3.0.3" || len(spec.Paths) == 0 {
		return []string{"expected OpenAPI 3.0.3 with paths"}
	}
	registered := map[string]bool{}
	var findings []string
	for _, pattern := range patterns {
		method, path, hasMethod := strings.Cut(pattern, " ")
		if !hasMethod {
			path = pattern
		}
		switch path {
		case "/ui", "/ui/", "/docs", "/docs/", "/mcp":
			continue
		}
		if !hasMethod {
			findings = append(findings, "REST pattern needs explicit method: "+pattern)
			continue
		}
		registered[method+" "+path] = true
	}
	documented := map[string]bool{}
	for path, item := range spec.Paths {
		for method, node := range item {
			switch method {
			case "get", "put", "post", "delete", "options", "head", "patch", "trace":
			default:
				continue
			}
			key := strings.ToUpper(method) + " " + path
			documented[key] = true
			var op operation
			if err := node.Decode(&op); err != nil {
				findings = append(findings, fmt.Sprintf("%s: decode operation: %v", key, err))
				continue
			}
			if len(op.Tags) == 0 || strings.TrimSpace(op.Tags[0]) == "" {
				findings = append(findings, key+": missing tag")
			}
			if len(op.Responses) == 0 {
				findings = append(findings, key+": missing response")
			}
			if !registered[key] {
				findings = append(findings, "spec operation not registered: "+key)
			}
		}
	}
	for key := range registered {
		if !documented[key] {
			findings = append(findings, "registered route missing from spec: "+key)
		}
	}
	slices.Sort(findings)
	return findings
}

func TestOpenAPIRouteGuardRejectsDrift(t *testing.T) {
	const valid = `openapi: 3.0.3
paths:
  /v1/fixture:
    get:
      tags: [fixture]
      responses:
        '200': {description: OK}
`
	for _, tc := range []struct {
		name, spec string
		patterns   []string
		want       string
	}{
		{"matching", valid, []string{"GET /v1/fixture", "GET /ui", "GET /ui/", "GET /docs", "GET /docs/", "/mcp"}, ""},
		{"new registration", valid, []string{"GET /v1/fixture", "POST /v1/new"}, "registered route missing from spec: POST /v1/new"},
		{"stale spec", valid, nil, "spec operation not registered: GET /v1/fixture"},
		{"changed method", valid, []string{"POST /v1/fixture"}, "registered route missing from spec: POST /v1/fixture"},
		{"no tag", strings.ReplaceAll(valid, "tags: [fixture]", "tags: []"), []string{"GET /v1/fixture"}, "missing tag"},
		{"no response", strings.ReplaceAll(valid, "responses:\n        '200': {description: OK}", "responses: {}"), []string{"GET /v1/fixture"}, "missing response"},
		{"bad yaml", "paths: [", nil, "parse spec"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := strings.Join(openAPIRouteFindings(tc.patterns, []byte(tc.spec)), "\n")
			if tc.want == "" && got != "" || tc.want != "" && !strings.Contains(got, tc.want) {
				t.Fatalf("findings=%q, want %q", got, tc.want)
			}
		})
	}
}

func TestAgentMountsRemainGuardedWhenDisabled(t *testing.T) {
	cfg := config.Config{}
	cfg.Server.APIKey = "test-key"
	s := newAPIServer(nil, cfg, nil, nil, nil, obs.New())
	h := s.Handler()
	for _, tc := range []struct {
		method, path string
		authorized   int
	}{
		{"POST", "/v1/agent/ask", 501}, {"POST", "/v1/agent/responses", 501}, {"GET", "/v1/agent/status", 200},
	} {
		t.Run(tc.path, func(t *testing.T) {
			for _, authorized := range []bool{false, true} {
				r := httptest.NewRequest(tc.method, tc.path, nil)
				if authorized {
					r.Header.Set("Authorization", "Bearer test-key")
				}
				rr := httptest.NewRecorder()
				h.ServeHTTP(rr, r)
				want := http.StatusUnauthorized
				if authorized {
					want = tc.authorized
				}
				if rr.Code != want {
					t.Errorf("authorized=%v code=%d, want %d", authorized, rr.Code, want)
				}
			}
		})
	}
}

func TestProductTextOpenAPI(t *testing.T) {
	type ref struct {
		Ref string `yaml:"$ref"`
	}
	var spec struct {
		Paths map[string]struct {
			Get  struct{ Parameters []ref }
			Post struct{ Responses map[string]yaml.Node }
		}
		Components struct {
			Schemas map[string]struct {
				OneOf    []ref `yaml:"oneOf"`
				Required []string
			}
		}
	}
	if err := yaml.Unmarshal(docs.OpenAPI, &spec); err != nil {
		t.Fatal(err)
	}
	for schema, want := range map[string][]ref{
		"ProductSearchRequest":  {{"#/components/schemas/ProductFeatureSearchRequest"}, {"#/components/schemas/ProductQuerySearchRequest"}},
		"ProductSearchResponse": {{"#/components/schemas/ProductFeatureSearchResponse"}, {"#/components/schemas/ProductQuerySearchResponse"}},
	} {
		if got := spec.Components.Schemas[schema].OneOf; !slices.Equal(got, want) {
			t.Errorf("%s oneOf = %v, want %v", schema, got, want)
		}
	}
	for _, field := range []string{"mode", "hits", "exhausted", "candidates_truncated", "meaning_status", "stores_not_materialized"} {
		if !slices.Contains(spec.Components.Schemas["ProductQuerySearchResponse"].Required, field) {
			t.Errorf("query response omits required field %s", field)
		}
	}
	for _, route := range []string{"/v1/products", "/v1/products/{id}"} {
		for _, param := range []ref{{"#/components/parameters/WithProductTexts"}, {"#/components/parameters/ProductTextKeys"}} {
			if !slices.Contains(spec.Paths[route].Get.Parameters, param) {
				t.Errorf("%s omits %s", route, param.Ref)
			}
		}
	}
	if _, ok := spec.Paths["/v1/products/search"].Post.Responses["502"]; !ok {
		t.Error("query search response does not document the 502")
	}
}
