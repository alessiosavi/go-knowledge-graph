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
