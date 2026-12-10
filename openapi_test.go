package phonezoom

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// TestOpenAPICoversEveryAPIRoute fails when a registered /api/ call is missing
// from openapi.json, lacks an operationId or summary, or when the document lists
// a page or a call that no longer exists. The core turns each operation into an
// MCP tool, so this list is what an agent can do.
func TestOpenAPICoversEveryAPIRoute(t *testing.T) {
	srv := httptest.NewServer(New(Config{Core: "http://core.invalid"}).Handler())
	defer srv.Close()
	resp, err := http.Get(srv.URL + "/api/openapi.json")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("openapi.json without a context token: %d", resp.StatusCode)
	}
	var doc struct {
		Servers []struct {
			URL string `json:"url"`
		} `json:"servers"`
		Paths      map[string]map[string]map[string]any `json:"paths"`
		Components struct {
			SecuritySchemes map[string]map[string]any `json:"securitySchemes"`
		} `json:"components"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&doc); err != nil {
		t.Fatal(err)
	}
	if len(doc.Servers) != 1 || doc.Servers[0].URL != Prefix {
		t.Errorf("servers = %+v, want one with url %s", doc.Servers, Prefix)
	}
	if doc.Components.SecuritySchemes["contextToken"]["name"] != contextHeader {
		t.Errorf("contextToken scheme = %v", doc.Components.SecuritySchemes["contextToken"])
	}

	want := map[string]bool{}
	for _, rt := range New(Config{}).routes() {
		key := httpMethodKey(rt.Method) + " " + rt.Path
		if rt.Page || !strings.HasPrefix(rt.Path, "/api/") || rt.Path == "/api/openapi.json" || rt.Path == "/api/{$}" {
			if _, listed := doc.Paths[rt.Path][httpMethodKey(rt.Method)]; listed {
				t.Errorf("%s is listed in openapi.json but is not a JSON call", key)
			}
			continue
		}
		want[key] = true
		op, ok := doc.Paths[rt.Path][httpMethodKey(rt.Method)]
		if !ok {
			t.Errorf("%s is registered but missing from openapi.json", key)
			continue
		}
		if id, _ := op["operationId"].(string); id == "" {
			t.Errorf("%s has no operationId", key)
		}
		if sum, _ := op["summary"].(string); sum == "" {
			t.Errorf("%s has no summary", key)
		}
		if rt.Method != http.MethodGet && rt.Body != nil && op["requestBody"] == nil {
			t.Errorf("%s takes a body but openapi.json has no requestBody", key)
		}
	}
	ids := map[string]string{}
	for p, item := range doc.Paths {
		for method, op := range item {
			key := method + " " + p
			if !want[key] {
				t.Errorf("openapi.json lists %s, which is not a registered JSON call", key)
			}
			id, _ := op["operationId"].(string)
			if other, dup := ids[id]; dup {
				t.Errorf("operationId %q is used by %s and %s", id, other, key)
			}
			ids[id] = key
		}
	}
}

// TestAPIRoutesComeFromRoutes fails when a /api/ handler is registered outside
// routes(), where openapi.json would not see it.
func TestAPIRoutesComeFromRoutes(t *testing.T) {
	direct := regexp.MustCompile(`HandleFunc\("[A-Z]+ /api/`)
	names, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range names {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		src, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		if loc := direct.FindIndex(src); loc != nil {
			t.Errorf("%s registers a /api/ route outside routes(): %s", name, src[loc[0]:loc[1]])
		}
	}
}
