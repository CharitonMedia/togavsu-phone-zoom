package phonezoom

import (
	"bytes"
	"html/template"
	"net/http"
	"net/url"

	"github.com/CharitonMedia/togavsu-phone-zoom/internal/zoom"
	"github.com/CharitonMedia/togavsu/pkg/modulekit"
)

type pageData struct {
	Title   string
	Context string
	CSRF    string
	Viewer  viewer
	Data    any
	Message string
	// Layout is the screen's panels in the viewer's order.
	Layout *screenLayout
}

type route struct {
	Method string
	Path   string
	// OperationID names the call in openapi.json; the core turns it into an MCP tool name.
	OperationID string
	Summary     string
	Admin       bool
	Page        bool
	// Body is the JSON schema of the request body, if the call takes one.
	Body map[string]any
	// BodyOptional marks a call that also runs with no body.
	BodyOptional bool
	// Idempotent lists the Idempotency-Key header, which the call passes to the core.
	Idempotent bool
	h          func(http.ResponseWriter, *http.Request, viewer)
	handler    http.HandlerFunc
}

func (s *Server) routes() []route {
	rs := []route{
		{Method: "GET", Path: "/setup", Summary: "Zoom setup tab", Admin: true, Page: true, h: s.setupPage},
		{Method: "GET", Path: "/api/setup", OperationID: "getSetup", Summary: "Setup state: scopes, webhook URL hint, settings (secrets masked)", Admin: true, h: s.setupAPI},
		{Method: "POST", Path: "/api/settings", OperationID: "saveSettings", Summary: "Save Zoom credentials, the inbox, text and transcript intervals, and the days texts stay in the inbox", Admin: true, Body: settingsSchema, h: s.saveSettings},
		{Method: "GET", Path: "/api/softphone", OperationID: "getSoftphone", Summary: "Softphone descriptor (embed URL, origin, messages)", h: s.softphoneAPI},
		{Method: "GET", Path: "/api/scopes", OperationID: "listScopes", Summary: "Required Zoom S2S admin scopes, call and SMS", Admin: true, h: s.scopesAPI},
	}
	for i := range rs {
		rs[i].handler = s.guard(rs[i].Admin, rs[i].h)
	}
	rs = append(rs, s.layoutRoutes()...)
	rs = append(rs,
		route{Method: "GET", Path: "/api/openapi.json", Summary: "This document", handler: s.openapi},
		route{Method: "GET", Path: "/api/{$}", Summary: "API index", handler: s.openapi},
	)
	return rs
}

var pages = template.Must(template.New("pages").Funcs(template.FuncMap{
	"prefix": func() string { return Prefix },
	"link": func(ctx, p string, kv ...string) string {
		q := url.Values{"context": {ctx}}
		for i := 0; i+1 < len(kv); i += two {
			if kv[i+1] != "" {
				q.Set(kv[i], kv[i+1])
			}
		}
		return Prefix + p + "?" + q.Encode()
	},
}).ParseFS(pagesFS, "pages/*.html"))

func (s *Server) render(w http.ResponseWriter, status int, name string, data any) {
	var buf bytes.Buffer
	if err := pages.ExecuteTemplate(&buf, name, data); err != nil {
		s.c.Log.Printf("phone-zoom: page %s: %v", name, err)
		http.Error(w, "the page could not be drawn", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'self'; form-action 'self'; base-uri 'none'")
	w.WriteHeader(status)
	_, _ = w.Write(buf.Bytes())
}

func (s *Server) setupPage(w http.ResponseWriter, r *http.Request, v viewer) {
	data, err := s.setupData(r, v)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	d := pageData{
		Title: "Zoom setup", Context: v.Token, Viewer: v, Data: data, Message: r.URL.Query().Get("message"),
		CSRF: r.Header.Get(modulekit.FrameSessionCSRFHeader),
	}
	d.Layout = s.arrange(r, v, "setup", d, "message")
	s.render(w, http.StatusOK, "setup", d)
}

func (s *Server) setupData(r *http.Request, v viewer) (map[string]any, error) {
	settings, err := s.loadSettingsMap(r.Context())
	if err != nil {
		// Setup still renders when the core settings call fails; fields stay empty.
		settings = map[string]string{}
	}
	masked := map[string]string{}
	for k, val := range settings {
		if k == "zoom_client_secret" || k == "zoom_webhook_secret" {
			if val != "" {
				masked[k] = "[redacted]"
			} else {
				masked[k] = ""
			}
			continue
		}
		masked[k] = val
	}
	_ = v
	return map[string]any{
		"Scopes":         zoom.AdminScopes,
		"WebhookPath":    zoom.WebhookPath,
		"WebhookEvents":  zoom.WebhookEvents,
		"EventScopes":    zoom.EventScopes,
		"SMSScopes":      zoom.SMSScopes,
		"SMSEvents":      zoom.SMSWebhookEvents,
		"SMSEventScopes": zoom.SMSEventScopes,
		"Settings":       masked,
		"HasAccount":     settings["zoom_account_id"] != "",
		"HasClient":      settings["zoom_client_id"] != "",
		"HasSecret":      settings["zoom_client_secret"] != "",
		"HasWebhook":     settings["zoom_webhook_secret"] != "",
	}, nil
}
