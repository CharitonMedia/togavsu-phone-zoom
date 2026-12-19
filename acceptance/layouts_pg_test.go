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

// The Zoom setup tab is arranged per person: Customize forms in the frame and agents
// through the core's layout API change the drawn order.
func TestZoomSetupArranged(t *testing.T) {
	k := installed(t)
	k.stopWorker()
	page := modulekit.LayoutPageID("phone-zoom", "setup")
	if pages := k.Admin.Must(http.StatusOK, "GET", "/api/v1/layout-pages?limit=200", nil).Body; !strings.Contains(pages, `"id":"`+page+`"`) {
		t.Fatalf("Zoom setup is not listed: %s", pages)
	}
	token := k.ContextFor("admin", "phone-zoom", "")
	open := func(query string) string {
		t.Helper()
		return k.want(k.Admin.Raw("GET", "/m/phone-zoom/setup"+query, nil, "X-Togavsu-Context-Token", token), http.StatusOK).Body
	}
	body := open("")
	if got := drawnPanels(body); got != "scopes webhook texting credentials|" || !strings.Contains(body, `class="page-setups"`) || !strings.Contains(body, modulekit.CoreStylesheet) {
		t.Fatalf("standard setup tab: %q %s", got, body)
	}
	body = open("?edit=1")
	if !strings.Contains(body, `aria-label="Hide: Texting"`) {
		t.Fatalf("Customize buttons missing: %s", body)
	}
	back := layoutBackRe.FindStringSubmatch(body)
	if back == nil {
		t.Fatalf("no layout form: %s", body)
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
			t.Fatalf("panel form: %d %s %s", r.Code, r.Loc, r.Body)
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
