package phonezoom

import (
	"bytes"
	"html/template"
	"net/http"
	"net/url"
	"strings"
	"sync"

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

// arrange draws page's panels, in the viewer's order, from the templates
// "<page>.<panel>" with data; an empty body is left out. When the core's layout call
// fails the panels come in the declared order with no setup bar. drop lists query
// parameters the layout forms must not carry back (a one-time notice).
func (s *Server) arrange(r *http.Request, v viewer, page string, data pageData, drop ...string) *screenLayout {
	// The frame may send its context token as a header; the layout view reads it from
	// the address, and the forms carry it back there.
	if r.URL.Query().Get(modulekit.ContextParam) == "" && v.Token != "" {
		r = r.Clone(r.Context())
		q := r.URL.Query()
		q.Set(modulekit.ContextParam, v.Token)
		r.URL.RawQuery = q.Encode()
	}
	out := &screenLayout{}
	var main, side []modulekit.LayoutPanel
	view, err := modulekit.LayoutViewFor(r, s.layoutClient(), page, layoutAction)
	ok := err == nil
	if ok {
		view.Back = withoutParams(view.Back, drop...)
		view.CSRF = r.Header.Get(modulekit.FrameSessionCSRFHeader)
		out.Bar, out.Hidden = view.Bar(), view.HiddenPanels("")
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
			sp := screenPanel{ID: p.ID, Title: p.Title, Body: template.HTML(buf.String())}
			if ok {
				sp.Buttons = view.Buttons(p.ID)
			}
			drawn = append(drawn, sp)
		}
		return drawn
	}
	out.Main, out.Side = draw(main), draw(side)
	return out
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
