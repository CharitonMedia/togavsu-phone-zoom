package acceptance

import (
	"html"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"

	"github.com/CharitonMedia/togavsu/pkg/modulekit"
)

var (
	layoutPanelRe = regexp.MustCompile(`data-panel="([a-z-]+)"`)
	layoutBackRe  = regexp.MustCompile(`name="back" value="([^"]*)"`)
)

// drawnPanels is a screen's panel order: main column, "|", side column.
func drawnPanels(body string) string {
	main, side, _ := strings.Cut(body, `<div class="matter-side">`)
	ids := func(s string) string {
		var out []string
		for _, m := range layoutPanelRe.FindAllStringSubmatch(s, -1) {
			out = append(out, m[1])
		}
		return strings.Join(out, " ")
	}
	return ids(main) + "|" + ids(side)
}

// safePath is a redirect address without its query, which holds the context token.
func safePath(loc string) string {
	p, _, _ := strings.Cut(loc, "?")
	return p
}

// The Zoom setup tab is arranged per person: Customize forms in the frame and agents
// through the core's layout API change the drawn order.
func TestZoomSetupArranged(t *testing.T) {
	k := installed(t)
	k.stopWorker()
	page := modulekit.LayoutPageID("phone-zoom", "setup")
	if pages := k.Admin.Must(http.StatusOK, "GET", "/api/v1/layout-pages?limit=200", nil).Body; !strings.Contains(pages, `"id":"`+page+`"`) {
		t.Fatalf("Zoom setup is not listed among %d bytes of layout pages", len(pages))
	}
	token := k.ContextFor("admin", "phone-zoom", "")
	open := func(query string) string {
		t.Helper()
		r := k.Admin.Raw("GET", "/m/phone-zoom/setup"+query, nil, "X-Togavsu-Context-Token", token)
		if r.Code != http.StatusOK {
			t.Fatalf("setup tab%s: status %d", query, r.Code)
		}
		return r.Body
	}
	body := open("")
	if got := drawnPanels(body); got != "scopes webhook texting credentials|" || !strings.Contains(body, `class="page-setups"`) || !strings.Contains(body, modulekit.CoreStylesheet) {
		t.Fatalf("standard setup tab: %q, setup bar %v, core stylesheet %v", got, strings.Contains(body, `class="page-setups"`), strings.Contains(body, modulekit.CoreStylesheet))
	}
	body = open("?edit=1")
	if !strings.Contains(body, `aria-label="Hide: Texting"`) {
		t.Fatalf("Customize buttons missing; drawn %q", drawnPanels(body))
	}
	back := layoutBackRe.FindStringSubmatch(body)
	if back == nil {
		t.Fatalf("no layout form; drawn %q", drawnPanels(body))
	}
	frame := k.NewClient() // a frame is an opaque origin: no session cookie
	for _, f := range []url.Values{
		{"panel": {"credentials"}, "op": {modulekit.PanelUp}, "past": {"texting"}},
		{"panel": {"texting"}, "op": {modulekit.PanelHide}},
		{"panel": {"scopes"}, "op": {modulekit.PanelSide}},
	} {
		f.Set("context", token)
		f.Set("page", "setup")
		f.Set("back", html.UnescapeString(back[1]))
		f.Set("edit", "1")
		r := frame.Do("POST", "/m/phone-zoom/layout/panel", f)
		if r.Code != http.StatusSeeOther || !strings.HasPrefix(r.Loc, "/m/phone-zoom/setup?") || strings.Contains(r.Loc, "couldn") {
			t.Fatalf("panel form: %d %s", r.Code, safePath(r.Loc))
		}
	}
	if got := drawnPanels(open("")); got != "webhook credentials|scopes" {
		t.Fatalf("setup after Customize: %q", got)
	}
	k.Admin.Must(http.StatusOK, "PUT", "/api/v1/me/layout?page="+page, map[string]any{"widgets": []map[string]any{
		{"widget_id": "credentials", "x": 0, "y": 0, "w": 8, "h": 1}, {"widget_id": "scopes", "x": 0, "y": 1, "w": 8, "h": 1},
		{"widget_id": "webhook", "x": 0, "y": 2, "w": 8, "h": 1}, {"widget_id": "texting", "x": 0, "y": 3, "w": 8, "h": 1}}})
	if got := drawnPanels(open("")); got != "credentials scopes webhook texting|" {
		t.Fatalf("setup after the agent's write: %q", got)
	}
}
