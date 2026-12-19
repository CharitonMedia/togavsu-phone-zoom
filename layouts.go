package phonezoom

import (
	"bytes"
	"context"
	"html/template"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/CharitonMedia/togavsu/pkg/modulekit"
)

// Screen layouts (PRD 8.6). The Zoom setup tab is split into panels the manifest
// declares under layout_pages. Each person arranges their copy with the core's setup
// bar and Customize buttons; the core keeps the arrangement and this module draws the
// panels in that order. A layout never changes who can open the tab or what it shows.

// layoutAction is the frame address of the layout form handler.
const layoutAction = Prefix + "/layout"

// screenLayout is one screen's panels in the viewer's order, ready to draw.
type screenLayout struct {
	Bar    template.HTML
	Hidden template.HTML
	Main   []screenPanel
	Side   []screenPanel
}

// screenPanel is one drawn panel: its head (title and Customize buttons) and body.
type screenPanel struct {
	ID      string
	Title   string
	Buttons template.HTML
	Body    template.HTML
}

func (s *Server) layoutClient() modulekit.LayoutClient {
	return modulekit.LayoutClient{Core: s.c.Core, Token: s.c.Token, Module: ID, HTTP: s.c.HTTP}
}

// declaredPages are the manifest's layout pages, the order drawn when the core can't
// answer.
var declaredPages = sync.OnceValues(func() (map[string]modulekit.LayoutPage, error) {
	b, err := packageFS.ReadFile("package/" + modulekit.ManifestFile)
	if err != nil {
		return nil, err
	}
	m, err := modulekit.ParseManifest(b)
	if err != nil {
		return nil, err
	}
	out := map[string]modulekit.LayoutPage{}
	for _, p := range m.LayoutPages {
		out[p.ID] = p
	}
	return out, nil
})

// layoutWait bounds the layout read when a screen is drawn. The core answers it in
// milliseconds; if the core takes the call and never answers, the screen still draws
// its panels in the declared order, without the setup bar, once this wait runs out.
// Only the layout read has this bound; the screen's data reads keep the request's
// context.
var layoutWait = time.Duration(three) * second

// arrange draws page's panels, in the viewer's order, from the templates
// "<page>.<panel>" with data; an empty body is left out. When the core's layout call
// fails or stalls the panels come in the declared order with no setup bar. drop lists
// query parameters the layout forms must not carry back (a one-time notice).
func (s *Server) arrange(r *http.Request, v viewer, page string, data pageData, drop ...string) *screenLayout {
	// The layout read uses the token the guard verified, whichever way the frame sent
	// it (address or header); the view reads it from the address, and the forms carry
	// it back there.
	lr := r.Clone(r.Context())
	q := lr.URL.Query()
	q.Del(modulekit.ContextParam)
	if v.Token != "" {
		q.Set(modulekit.ContextParam, v.Token)
	}
	lr.URL.RawQuery = q.Encode()
	ctx, cancel := context.WithTimeout(r.Context(), layoutWait)
	defer cancel()
	out := &screenLayout{}
	var main, side []modulekit.LayoutPanel
	view, err := modulekit.LayoutViewFor(lr.WithContext(ctx), s.layoutClient(), page, layoutAction)
	ok := err == nil
	if ok {
		view.Back = withoutParams(view.Back, drop...)
		main, side = view.Column("", false), view.Column("", true)
	} else {
		s.c.Log.Printf("phone-zoom: layout %s: %v", page, err)
		declared, perr := declaredPages()
		if perr == nil {
			for _, p := range declared[page].Panels {
				if p.Hidden {
					continue
				}
				lp := modulekit.LayoutPanel{ID: p.ID, Title: p.Title, Side: p.Side}
				if p.Side {
					side = append(side, lp)
				} else {
					main = append(main, lp)
				}
			}
		}
	}
	draw := func(ps []modulekit.LayoutPanel) []screenPanel {
		var drawn []screenPanel
		for _, p := range ps {
			name := page + "." + p.ID
			if pages.Lookup(name) == nil {
				continue
			}
			var buf bytes.Buffer
			if err := pages.ExecuteTemplate(&buf, name, data); err != nil {
				s.c.Log.Printf("phone-zoom: panel %s: %v", name, err)
				continue
			}
			if strings.TrimSpace(buf.String()) == "" {
				continue
			}
			drawn = append(drawn, screenPanel{ID: p.ID, Title: p.Title, Body: template.HTML(buf.String())})
		}
		return drawn
	}
	out.Main, out.Side = draw(main), draw(side)
	if ok {
		// The Customize buttons move a panel past the panel the viewer sees next to it,
		// so they come from the panels drawn here, not from every panel the core lists.
		view = drawnOnly(view, out.Main, out.Side)
		out.Bar, out.Hidden = view.Bar(), view.HiddenPanels("")
		for i := range out.Main {
			out.Main[i].Buttons = view.Buttons(out.Main[i].ID)
		}
		for i := range out.Side {
			out.Side[i].Buttons = view.Buttons(out.Side[i].ID)
		}
	}
	return out
}

// drawnOnly keeps in view's arrangement the hidden panels (for the Customize list of
// hidden panels) and the shown panels that were drawn, in the viewer's order. A shown
// panel with no body on this screen is left out, so no button moves a panel past it.
func drawnOnly(view modulekit.LayoutView, cols ...[]screenPanel) modulekit.LayoutView {
	drawn := map[string]bool{}
	for _, col := range cols {
		for _, p := range col {
			drawn[p.ID] = true
		}
	}
	var keep []modulekit.LayoutPanel
	for _, p := range view.Arrangement.Panels {
		if p.Hidden || drawn[p.ID] {
			keep = append(keep, p)
		}
	}
	view.Arrangement.Panels = keep
	return view
}

func withoutParams(addr string, names ...string) string {
	u, err := url.Parse(addr)
	if err != nil {
		return addr
	}
	q := u.Query()
	for _, n := range names {
		q.Del(n)
	}
	u.RawQuery = q.Encode()
	return u.String()
}
