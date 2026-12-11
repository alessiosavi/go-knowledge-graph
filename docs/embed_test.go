package docs

import (
	"strings"
	"testing"

	"go.yaml.in/yaml/v4"
)

func TestOpenAPIAgentAskIDHeaders(t *testing.T) {
	type reference struct {
		Ref string `yaml:"$ref"`
	}
	type response struct {
		reference `yaml:",inline"`
		Headers   map[string]reference `yaml:"headers"`
	}
	var spec struct {
		Paths map[string]struct {
			Post struct {
				Responses map[string]response `yaml:"responses"`
			} `yaml:"post"`
		} `yaml:"paths"`
		Components struct {
			Responses map[string]response `yaml:"responses"`
		} `yaml:"components"`
	}
	if err := yaml.Unmarshal(OpenAPI, &spec); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/v1/agent/ask", "/v1/agent/answer", "/v1/agent/ask/stream", "/v1/agent/responses"} {
		statuses := []string{"200", "400", "501", "502", "504"}
		if path == "/v1/agent/responses" {
			statuses = append(statuses, "401", "413")
		}
		for _, status := range statuses {
			res := spec.Paths[path].Post.Responses[status]
			if name, ok := strings.CutPrefix(res.Ref, "#/components/responses/"); ok {
				res = spec.Components.Responses[name]
			}
			if got := res.Headers["X-Gkg-Ask-Id"].Ref; got != "#/components/headers/AskId" {
				t.Errorf("POST %s %s ask ID header reference = %q", path, status, got)
			}
		}
	}
}

// The status schema documents what an empty domain means; an unquoted flow
// scalar with a comma would truncate the sentence and add a stray key.
func TestOpenAPIStatusDomainDescription(t *testing.T) {
	var spec struct {
		Components struct {
			Schemas map[string]struct {
				Properties map[string]map[string]any `yaml:"properties"`
			} `yaml:"schemas"`
		} `yaml:"components"`
	}
	if err := yaml.Unmarshal(OpenAPI, &spec); err != nil {
		t.Fatal(err)
	}
	domain := spec.Components.Schemas["Status"].Properties["domain"]
	const want = "Assigned domain ID, or an empty string before assignment."
	if len(domain) != 2 || domain["type"] != "string" || domain["description"] != want {
		t.Fatalf("Status.domain = %#v, want type string and description %q", domain, want)
	}
}

func TestOpenAPILegacyAnswerDeprecation(t *testing.T) {
	type header struct {
		Ref string `yaml:"$ref"`
	}
	var spec struct {
		Paths map[string]struct {
			Post struct {
				Deprecated  bool
				Description string
				Responses   map[string]struct {
					Headers map[string]header
				}
			}
		}
	}
	if err := yaml.Unmarshal(OpenAPI, &spec); err != nil {
		t.Fatal(err)
	}
	answer := spec.Paths["/v1/agent/answer"].Post
	if !answer.Deprecated || !strings.Contains(answer.Description, "POST /v1/agent/responses") {
		t.Fatal("POST /v1/agent/answer must be deprecated and name its successor")
	}
	// A 401 comes from the route-agnostic auth layer, before the handler sets the headers.
	for _, status := range []string{"200", "400", "413", "501", "502", "504"} {
		h := answer.Responses[status].Headers
		if h["Deprecation"].Ref != "#/components/headers/AnswerDeprecation" || h["Link"].Ref != "#/components/headers/AnswerSuccessor" {
			t.Errorf("POST /v1/agent/answer %s deprecation headers = %v", status, h)
		}
	}
}
