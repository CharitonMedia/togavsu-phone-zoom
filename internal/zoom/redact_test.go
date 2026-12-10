package zoom

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"
)

// shareLink is a CORE-44 file share link in its real shape: the firm's host,
// /share/f/ and a base64url token of 32 bytes in the path, with no query string
// (core internal/core/file_share.go).
func shareLink(seed string) string {
	token := sha256.Sum256([]byte(seed))
	return "https://firm.example/share/f/" + base64.RawURLEncoding.EncodeToString(token[:])
}

// Carrier records: RedactMedia replaces the characters of every attachment
// address, share link and signed URL with [removed] in place, leaves every other
// byte as received, and lists each path it replaced.
func TestRedactMediaCarrierRecord(t *testing.T) {
	share := shareLink("first")
	other := shareLink("second")
	escaped := strings.ReplaceAll(shareLink("third"), "/", `\/`)
	for name, c := range map[string]struct {
		raw   string
		links []string
		want  string
		paths []string
	}{
		"received, attachment download_url and file_url": {
			`{"event":"phone.sms_received","payload":{"account_id":"a","object":{"message_id":"m","message":"","attachments":[{"id":"att-1","name":"photo.jpg","size":12,"type":"JPG","download_url":"https://zoom.us/v2/download/sms/att-1"},{"id":"att-2","file_url":"/v2/files/att-2"}]}},"event_ts":1765292645000}`,
			nil,
			`{"event":"phone.sms_received","payload":{"account_id":"a","object":{"message_id":"m","message":"","attachments":[{"id":"att-1","name":"photo.jpg","size":12,"type":"JPG","download_url":"[removed]"},{"id":"att-2","file_url":"[removed]"}]}},"event_ts":1765292645000}`,
			[]string{"payload.object.attachments[0].download_url", "payload.object.attachments[1].file_url"},
		},
		"send answer repeating a share link": {
			`{"message_id":"m-1","session_id":"s-1","note":"` + share + `"}`,
			[]string{share},
			`{"message_id":"m-1","session_id":"s-1","note":"[removed]"}`,
			[]string{"note"},
		},
		"failed send, address in the reason": {
			`{"event":"phone.sms_sent_failed","payload":{"object":{"message_id":"m","failure_reason":"couldn't fetch ` + share + `"}}}`,
			nil,
			`{"event":"phone.sms_sent_failed","payload":{"object":{"message_id":"m","failure_reason":"[removed]"}}}`,
			[]string{"payload.object.failure_reason"},
		},
		"escaped address, pretty printed": {
			"{\n  \"payload\" : {\"object\": {\"attachments\": [ {\"download_url\" : \"https:\\/\\/zoom.us\\/d?access_token=x\\u0026y=2\"} ] } }\n}\n",
			nil,
			"{\n  \"payload\" : {\"object\": {\"attachments\": [ {\"download_url\" : \"[removed]\"} ] } }\n}\n",
			[]string{"payload.object.attachments[0].download_url"},
		},
		"share link in the message text, no links given": {
			`{"event":"phone.sms_received","payload":{"object":{"message_id":"m","message":"Is this the notice? ` + share + `","attachments":[]}}}`,
			nil,
			`{"event":"phone.sms_received","payload":{"object":{"message_id":"m","message":"[removed]","attachments":[]}}}`,
			[]string{"payload.object.message"},
		},
		"share link in an unrelated field, escaped, no links given": {
			`{"event":"phone.sms_sent","payload":{"object":{"message_id":"m","labels":["` + escaped + `"],"subject":"Copy of ` + other + `"}}}`,
			nil,
			`{"event":"phone.sms_sent","payload":{"object":{"message_id":"m","labels":["[removed]"],"subject":"[removed]"}}}`,
			[]string{"payload.object.labels[0]", "payload.object.subject"},
		},
		"share link passed on inside another address": {
			`{"payload":{"object":{"note":"https://carrier.example/fetch/https%3A%2F%2Ffirm.example%2Fshare%2Ff%2Fabc"}}}`,
			nil,
			`{"payload":{"object":{"note":"[removed]"}}}`,
			[]string{"payload.object.note"},
		},
		"client's maps link in the message text stays": {
			`{"event":"phone.sms_received","payload":{"object":{"message_id":"m","message":"Meet me here https://maps.example/?q=Kirksville+MO&z=12","attachments":[]}}}`,
			nil,
			`{"event":"phone.sms_received","payload":{"object":{"message_id":"m","message":"Meet me here https://maps.example/?q=Kirksville+MO&z=12","attachments":[]}}}`,
			[]string{},
		},
		"signed URL outside the message text": {
			`{"code":3001,"message":"Couldn't fetch https://bucket.example/x?X-Amz-Signature=s"}`,
			nil,
			`{"code":3001,"message":"[removed]"}`,
			[]string{"message"},
		},
		"no media": {
			`{"event":"phone.sms_sent","payload":{"object":{"message_id":"m","message":"Hi, this is Avery Sample.","attachments":[],"date_time":"2026-12-09T15:00:00Z"}}}`,
			nil,
			`{"event":"phone.sms_sent","payload":{"object":{"message_id":"m","message":"Hi, this is Avery Sample.","attachments":[],"date_time":"2026-12-09T15:00:00Z"}}}`,
			[]string{},
		},
	} {
		got, paths, err := RedactMedia([]byte(c.raw), c.links)
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if string(got) != c.want {
			t.Errorf("%s:\n got  %s\n want %s", name, got, c.want)
		}
		if paths == nil || strings.Join(paths, "|") != strings.Join(c.paths, "|") {
			t.Errorf("%s: paths %q, want %q", name, paths, c.paths)
		}
		if !json.Valid(got) {
			t.Errorf("%s: the result isn't JSON", name)
		}
	}
	for _, bad := range []string{`not json`, `{"payload":`, ``} {
		if _, _, err := RedactMedia([]byte(bad), nil); err == nil {
			t.Errorf("%q was read", bad)
		}
	}
}
