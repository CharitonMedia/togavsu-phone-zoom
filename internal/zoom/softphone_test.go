package zoom

import (
	"testing"
)

func TestSoftphoneDescriptor(t *testing.T) {
	d := Descriptor()
	if d.EmbedURL != EmbedURL {
		t.Fatalf("embed_url = %q", d.EmbedURL)
	}
	if d.AllowedOrigin != AllowedOrigin {
		t.Fatalf("allowed_origin = %q", d.AllowedOrigin)
	}
	want := map[string]string{
		"onZoomPhoneIframeApiReady":   "ready",
		"zp-ready":                    "ready",
		"zp-iframe-ready":             "ready",
		"zp-call-ringing-event":       "call_started",
		"zp-call-connected-event":     "call_started",
		"zp-call-ended-event":         "call_ended",
		"zp-call-log-completed-event": "call_ended",
		"zp-make-call":                "dial",
	}
	if len(d.Messages) != len(want) {
		t.Fatalf("messages len = %d, want %d: %#v", len(d.Messages), len(want), d.Messages)
	}
	for k, v := range want {
		if d.Messages[k] != v {
			t.Errorf("messages[%q] = %q, want %q", k, d.Messages[k], v)
		}
	}
}

func TestEmbedOrigin(t *testing.T) {
	for _, tc := range []struct{ embed, origin string }{
		{EmbedURL, AllowedOrigin}, {"https://example.test:8443/frame", "https://example.test:8443"}, {"javascript:alert(1)", ""}, {"https://user:pass@example.test/frame", ""},
	} {
		if got := Origin(tc.embed); got != tc.origin {
			t.Errorf("Origin(%q)=%q", tc.embed, got)
		}
	}
}
func TestSoftphoneConstants(t *testing.T) {
	if EmbedURL != "https://applications.zoom.us/integration/phone/embeddablephone/home" {
		t.Fatalf("EmbedURL = %q", EmbedURL)
	}
	if AllowedOrigin != "https://applications.zoom.us" {
		t.Fatalf("AllowedOrigin = %q", AllowedOrigin)
	}
}
