package phonezoom

import (
	"net/http"
	"strconv"
	"strings"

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

// settingsSchema is the request body of POST /api/settings. Every field is
// optional; a blank or "[redacted]" secret keeps the saved one.
var settingsSchema = map[string]any{
	"type":        "object",
	"description": "Send only the settings to change. Whole numbers may be sent as strings.",
	"properties": map[string]any{
		"zoom_account_id":          map[string]any{"type": "string", "description": "Zoom Server-to-Server OAuth account id"},
		"zoom_client_id":           map[string]any{"type": "string", "description": "Zoom Server-to-Server OAuth client id"},
		"zoom_client_secret":       map[string]any{"type": "string", "description": "Zoom client secret. Blank keeps the saved one."},
		"zoom_webhook_secret":      map[string]any{"type": "string", "description": "Zoom webhook secret token. Blank keeps the saved one."},
		"inbox_retry_seconds":      map[string]any{"type": "string", "description": "Inbox retry interval in seconds, a positive whole number"},
		"transcript_retry_seconds": map[string]any{"type": "string", "description": "Voicemail transcript retry interval in seconds, a positive whole number"},
		"sms_process_seconds":      map[string]any{"type": "string", "description": "Text processing interval in seconds, a positive whole number"},
		"sms_inbox_days":           map[string]any{"type": "string", "description": "Days to keep texts in the Zoom inbox, a positive whole number"},
	},
}

// apiDoc builds openapi.json from routes(): every JSON call, never a page.
func (s *Server) apiDoc() map[string]any {
	paths := map[string]any{}
	for _, rt := range s.routes() {
		if rt.Page || rt.Path == "/api/openapi.json" || rt.Path == "/api/{$}" {
			continue
		}
		item, _ := paths[rt.Path].(map[string]any)
		if item == nil {
			item = map[string]any{}
		}
		op := map[string]any{
			"operationId": rt.OperationID,
			"summary":     rt.Summary,
			"responses": map[string]any{
				"200": map[string]any{
					"description": "OK",
					"content":     map[string]any{"application/json": map[string]any{"schema": map[string]any{"type": "object"}}},
				},
				"default": map[string]any{"$ref": "#/components/responses/Error"},
			},
		}
		if rt.Admin {
			op["description"] = "Administrators only. Anyone else gets not_found."
		}
		params := pathParams(rt.Path)
		if rt.Idempotent {
			params = append(params, map[string]any{"name": idempotencyHeader, "in": "header", "required": false,
				"description": "A key of your choosing; a retry with the same key is applied once.", "schema": map[string]any{"type": "string"}})
		}
		if len(params) > 0 {
			op["parameters"] = params
		}
		if rt.Body != nil {
			op["requestBody"] = map[string]any{
				"required": !rt.BodyOptional,
				"content":  map[string]any{"application/json": map[string]any{"schema": rt.Body}},
			}
		}
		item[httpMethodKey(rt.Method)] = op
		paths[rt.Path] = item
	}
	return map[string]any{
		"openapi": "3.0.3",
		"info": map[string]any{
			"title":       "Zoom (phone-zoom)",
			"version":     Version,
			"description": "Agent API of the phone-zoom Togavsu module, served by the core under /m/phone-zoom/api/. Every call carries the viewer's X-Togavsu-Context-Token, and the module acts only as that viewer can.",
		},
		"servers":  []any{map[string]any{"url": Prefix}},
		"security": []any{map[string]any{"contextToken": []any{}}},
		"paths":    paths,
		"components": map[string]any{
			"securitySchemes": map[string]any{
				"contextToken": map[string]any{"type": "apiKey", "in": "header", "name": contextHeader},
			},
			"responses": map[string]any{
				"Error": map[string]any{
					"description": "Refused",
					"content":     map[string]any{"application/json": map[string]any{"schema": map[string]any{"$ref": "#/components/schemas/Error"}}},
				},
			},
			"schemas": map[string]any{
				"Error": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"code":    map[string]any{"type": "string"},
						"message": map[string]any{"type": "string"},
					},
					"required": []any{"code", "message"},
				},
			},
		},
	}
}

// pathParams lists a path's {name} segments as OpenAPI path parameters.
func pathParams(p string) []any {
	var out []any
	for _, seg := range strings.Split(p, "/") {
		if strings.HasPrefix(seg, "{") && strings.HasSuffix(seg, "}") && seg != "{$}" {
			out = append(out, map[string]any{"name": strings.Trim(seg, "{}"), "in": "path", "required": true, "schema": map[string]any{"type": "string"}})
		}
	}
	return out
}

func (s *Server) openapi(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, s.apiDoc())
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
