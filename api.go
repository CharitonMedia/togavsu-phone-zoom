package phonezoom

import (
	"net/http"
	"strconv"

	"github.com/CharitonMedia/togavsu-phone-zoom/internal/zoom"
)

func (s *Server) setupAPI(w http.ResponseWriter, r *http.Request, v viewer) {
	data, err := s.setupData(r, v)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, data)
}

func (s *Server) scopesAPI(w http.ResponseWriter, _ *http.Request, _ viewer) {
	writeJSON(w, http.StatusOK, map[string]any{"scopes": zoom.AdminScopes, "event_scopes": zoom.EventScopes, "webhook_events": zoom.WebhookEvents, "webhook_path": zoom.WebhookPath,
		"sms_scopes": zoom.SMSScopes, "sms_event_scopes": zoom.SMSEventScopes, "sms_webhook_events": zoom.SMSWebhookEvents})
}

func (s *Server) softphoneAPI(w http.ResponseWriter, _ *http.Request, _ viewer) {
	writeJSON(w, http.StatusOK, s.softphoneDescriptor())
}

type settingsInput struct {
	ZoomAccountID          string `json:"zoom_account_id"`
	ZoomClientID           string `json:"zoom_client_id"`
	ZoomClientSecret       string `json:"zoom_client_secret"`
	ZoomWebhookSecret      string `json:"zoom_webhook_secret"`
	InboxRetrySeconds      string `json:"inbox_retry_seconds"`
	TranscriptRetrySeconds string `json:"transcript_retry_seconds"`
	SMSProcessSeconds      string `json:"sms_process_seconds"`
	SMSInboxDays           string `json:"sms_inbox_days"`
}

func (s *Server) saveSettings(w http.ResponseWriter, r *http.Request, v viewer) {
	var in settingsInput
	if err := bind(r, &in); err != nil {
		s.fail(w, r, err)
		return
	}
	values := map[string]string{}
	for key, value := range map[string]string{"inbox_retry_seconds": in.InboxRetrySeconds, "transcript_retry_seconds": in.TranscriptRetrySeconds, "sms_process_seconds": in.SMSProcessSeconds, "sms_inbox_days": in.SMSInboxDays} {
		if value != "" {
			n, err := strconv.Atoi(value)
			if err != nil || n < one {
				s.fail(w, r, unprocessable(key+" must be a positive whole number", nil))
				return
			}
			values[key] = value
		}
	}
	if in.ZoomAccountID != "" {
		values["zoom_account_id"] = in.ZoomAccountID
	}
	if in.ZoomClientID != "" {
		values["zoom_client_id"] = in.ZoomClientID
	}
	if in.ZoomClientSecret != "" && in.ZoomClientSecret != "[redacted]" {
		values["zoom_client_secret"] = in.ZoomClientSecret
	}
	if in.ZoomWebhookSecret != "" && in.ZoomWebhookSecret != "[redacted]" {
		values["zoom_webhook_secret"] = in.ZoomWebhookSecret
	}
	if len(values) == 0 {
		s.fail(w, r, unprocessable("no settings to save", nil))
		return
	}
	if err := s.call(r.Context(), http.MethodPut, "/api/v1/modules/"+ID+"/own-settings", v.Token, values, nil); err != nil {
		s.fail(w, r, err)
		return
	}
	// Clear cached Zoom token so the next call picks up new credentials.
	s.tokenMu.Lock()
	s.token = ""
	s.expiry = s.now()
	s.tokenMu.Unlock()
	s.done(w, r, http.StatusOK, map[string]any{"saved": true})
}

func (s *Server) openapi(w http.ResponseWriter, _ *http.Request) {
	paths := map[string]any{}
	for _, rt := range s.routes() {
		if rt.Path == "/api/openapi.json" || rt.Path == "/api/{$}" {
			continue
		}
		item, _ := paths[rt.Path].(map[string]any)
		if item == nil {
			item = map[string]any{}
		}
		item[httpMethodKey(rt.Method)] = map[string]any{
			"summary": rt.Summary,
			"responses": map[string]any{
				"200": map[string]any{"description": "OK"},
			},
		}
		paths[rt.Path] = item
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"openapi": "3.0.3",
		"info": map[string]any{
			"title":   "Zoom (phone-zoom)",
			"version": Version,
		},
		"paths": paths,
	})
}

func httpMethodKey(m string) string {
	switch m {
	case http.MethodGet:
		return "get"
	case http.MethodPost:
		return "post"
	case http.MethodPut:
		return "put"
	case http.MethodPatch:
		return "patch"
	case http.MethodDelete:
		return "delete"
	default:
		return "get"
	}
}
