package httpapi

import (
	"net/http"
	"regexp"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"gopkg.in/yaml.v3"
)

// Invalid YAML reached main once, and routes have drifted from the spec
// before. This test parses the embedded document and pins it to the
// router both ways: undocumented route or routeless documented path.
var pathParamPattern = regexp.MustCompile(`\{[^/{}]*\}`)

// normalisePath drops parameter names, so the spec's {id} and a route's
// {orderId} compare equal.
func normalisePath(route string) string {
	return pathParamPattern.ReplaceAllString(route, "{}")
}

// specRoutes parses the embedded openapi.yaml into "METHOD path" keys.
func specRoutes(t *testing.T) map[string]bool {
	t.Helper()
	raw, err := openAPISpec.ReadFile("openapi.yaml")
	if err != nil {
		t.Fatalf("read the embedded openapi.yaml: %v", err)
	}
	var doc struct {
		Paths map[string]map[string]any `yaml:"paths"`
	}
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("openapi.yaml is not valid YAML: %v", err)
	}
	spec := map[string]bool{}
	for path, methods := range doc.Paths {
		for method := range methods {
			spec[strings.ToUpper(method)+" "+normalisePath(path)] = true
		}
	}
	if len(spec) == 0 {
		t.Fatal("openapi.yaml parsed to zero paths; the document or the parsing is wrong")
	}
	return spec
}

func TestOpenAPIMatchesTheRouter(t *testing.T) {
	t.Parallel()
	server := newUnitServer(false)
	routes := map[string]bool{}
	err := chi.Walk(server.router, func(method, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		routes[method+" "+normalisePath(route)] = true
		return nil
	})
	if err != nil {
		t.Fatalf("walk the router: %v", err)
	}

	// deliberate exceptions: the vendored assets are static files, not
	// API surface; everything else must be documented
	allowed := map[string]bool{"GET /docs/assets/*": true}
	spec := specRoutes(t)

	for route := range routes {
		if allowed[route] {
			continue
		}
		if !spec[route] {
			t.Errorf("route %s has no entry in openapi.yaml", route)
		}
	}
	for entry := range spec {
		if !routes[entry] {
			t.Errorf("openapi.yaml documents %s, but the router has no such route", entry)
		}
	}
}
