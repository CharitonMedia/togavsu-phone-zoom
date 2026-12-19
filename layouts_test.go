package phonezoom

import (
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// Every declared panel has a body template, and with no core to answer the setup tab
// draws in the declared order with no setup bar.
func TestSetupFallsBackToDeclaredOrder(t *testing.T) {
	declared, err := declaredPages()
	if err != nil {
		t.Fatal(err)
	}
	if len(declared) != 1 {
		t.Fatalf("declared pages: %d", len(declared))
	}
	for _, p := range declared["setup"].Panels {
		if pages.Lookup("setup."+p.ID) == nil {
			t.Errorf("panel setup.%s has no template", p.ID)
		}
	}
	dead := httptest.NewServer(http.NotFoundHandler())
	dead.Close()
	s := New(Config{Core: dead.URL, Token: "synthetic-token", Log: log.New(io.Discard, "", 0)})
	r := httptest.NewRequest("GET", "/setup?edit=1", nil)
	d := pageData{Title: "Zoom setup", Data: map[string]any{"Settings": map[string]string{}}}
	l := s.arrange(r, viewer{Token: "synthetic-context"}, "setup", d)
	var ids []string
	for _, p := range l.Main {
		ids = append(ids, p.ID)
		if p.Buttons != "" {
			t.Error("fallback drew Customize buttons")
		}
	}
	if got := strings.Join(ids, " "); got != "scopes webhook texting credentials" || l.Bar != "" || len(l.Side) != 0 {
		t.Fatalf("fallback order %q", got)
	}
}
