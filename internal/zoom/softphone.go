package zoom

import "net/url"

// EmbedURL is Zoom Phone Smart Embed's iframe address (Zoom-fixed).
const EmbedURL = "https://applications.zoom.us/integration/phone/embeddablephone/home"

// AllowedOrigin is the only origin the softphone bridge accepts (MOD-ZOM-05).
const AllowedOrigin = "https://applications.zoom.us"

// SoftphoneDescriptor is the phone.provider.v1 softphone operation result.
type SoftphoneDescriptor struct {
	EmbedURL      string            `json:"embed_url"`
	AllowedOrigin string            `json:"allowed_origin"`
	Messages      map[string]string `json:"messages"`
}

// Messages maps Zoom Smart Embed postMessage types to phone message types
// (ready, call_started, call_ended, dial).
var Messages = map[string]string{
	"onZoomPhoneIframeApiReady":   "ready",
	"zp-ready":                    "ready",
	"zp-iframe-ready":             "ready",
	"zp-call-ringing-event":       "call_started",
	"zp-call-connected-event":     "call_started",
	"zp-call-ended-event":         "call_ended",
	"zp-call-log-completed-event": "call_ended",
	"zp-make-call":                "dial",
}

// Descriptor returns the softphone embed address, pinned origin, and message map.
func Descriptor() SoftphoneDescriptor {
	msgs := make(map[string]string, len(Messages))
	for k, v := range Messages {
		msgs[k] = v
	}
	return SoftphoneDescriptor{
		EmbedURL:      EmbedURL,
		AllowedOrigin: Origin(EmbedURL),
		Messages:      msgs,
	}
}

// Origin derives the frame bridge's exact origin from its embed URL.
func Origin(embed string) string {
	u, err := url.Parse(embed)
	if err != nil || u.User != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") {
		return ""
	}
	return u.Scheme + "://" + u.Host
}
