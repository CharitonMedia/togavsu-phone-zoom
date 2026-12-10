package phonezoom

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"log"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

// Carrier records: a texting webhook's record keeps the exact bytes and only
// Zoom's signing and timing headers, content-type, date and the tracking id.
// Zoom's verification token in an authorization header, a cookie and every other
// header are left out. signature_verified is the module's own check.
func TestWebhookRecordKeepsOnlyCarrierHeaders(t *testing.T) {
	var logs bytes.Buffer
	at := time.Date(2026, 12, 9, 15, 4, 5, 0, time.FixedZone("CST", -6*3600))
	srv := New(Config{Log: log.New(&logs, "", 0), Now: func() time.Time { return at }})
	raw := []byte(`{"event":"phone.sms_received","event_ts":1765292645000,"payload":{"object":{"message_id":"m-1","message":"Hi, this is Avery Sample."}}}`)
	token, cookie := uuid.NewString(), uuid.NewString()
	h := http.Header{}
	h.Set("x-zm-signature", "v0=synthetic")
	h.Set("x-zm-request-timestamp", "1765292645")
	h.Set("Content-Type", "application/json; charset=utf-8")
	h.Set("Date", at.UTC().Format(http.TimeFormat))
	h.Set("x-zm-trackingid", "v=2.0;clid=us06;rid=WEB_synthetic")
	h.Set("Authorization", token)
	h.Set("Cookie", "session="+cookie)
	h.Set("User-Agent", "Zoom Marketplace/1.0a")
	h.Set("X-Togavsu-Inbound-Hook", "zoom")

	rec := srv.webhookRecord("phone.sms_received", at, h, raw, true)
	if rec == nil {
		t.Fatal("no record")
	}
	got, err := base64.StdEncoding.DecodeString(rec.PayloadBase64)
	if err != nil || !bytes.Equal(got, raw) {
		t.Fatalf("payload isn't the exact webhook bytes: %v", err)
	}
	want := map[string]string{
		"x-zm-signature":         "v0=synthetic",
		"x-zm-request-timestamp": "1765292645",
		"content-type":           "application/json; charset=utf-8",
		"date":                   at.UTC().Format(http.TimeFormat),
		"x-zm-trackingid":        "v=2.0;clid=us06;rid=WEB_synthetic",
	}
	if len(rec.Headers) != len(want) {
		t.Fatalf("headers: %v", rec.Headers)
	}
	for k, v := range want {
		if rec.Headers[k] != v {
			t.Fatalf("header %s = %q, want %q", k, rec.Headers[k], v)
		}
	}
	b, _ := json.Marshal(rec)
	for _, secret := range []string{token, cookie, "authorization", "cookie", "user-agent"} {
		if strings.Contains(strings.ToLower(string(b)), strings.ToLower(secret)) {
			t.Fatalf("the record holds %q", secret)
		}
	}
	if rec.Source != "webhook" || !rec.SignatureVerified || rec.ReceivedAt != "2026-12-09T21:04:05Z" {
		t.Fatalf("record: %+v", rec)
	}
	// A body with no media is kept byte for byte: redacted is [] and the hash is
	// the original's.
	if rec.Redacted == nil || len(rec.Redacted) != 0 || !strings.Contains(string(b), `"redacted":[]`) || rec.PayloadSHA256 != sha256Hex(raw) {
		t.Fatalf("record: %+v", rec)
	}
	if r := srv.webhookRecord("phone.sms_sent", at, h, raw, false); r == nil || r.SignatureVerified {
		t.Fatalf("a failed check must read false: %+v", r)
	}
	// Webhooks that become no texting event get no record.
	for _, event := range []string{"phone.callee_ended", "phone.voicemail_received", "endpoint.url_validation"} {
		if srv.webhookRecord(event, at, h, raw, true) != nil {
			t.Fatalf("a record for %s", event)
		}
	}
}

// Carrier records: a body over 256 KiB gets no record and a log line that says so
// without the body. A body at the limit is kept.
func TestCarrierRecordSizeLimit(t *testing.T) {
	var logs bytes.Buffer
	srv := New(Config{Log: log.New(&logs, "", 0)})
	marker := "Avery Sample " + uuid.NewString()
	over := []byte(marker + strings.Repeat("x", 256*1024))
	if rec := srv.newCarrierRecord(sourceWebhook, "phone.sms_received webhook", time.Now(), http.Header{}, webhookRecordHeaders, over, true, nil); rec != nil {
		t.Fatal("a record over the limit")
	}
	if !strings.Contains(logs.String(), "carrier record left out") || strings.Contains(logs.String(), marker) {
		t.Fatalf("log: %s", logs.String())
	}
	if rec := srv.newCarrierRecord(sourceAPIResponse, "send answer", time.Now(), http.Header{}, apiResponseRecordHeaders, []byte(`{"message":"`+strings.Repeat("x", 256*1024-len(`{"message":""}`))+`"}`), false, nil); rec == nil || rec.SignatureVerified {
		t.Fatalf("a body at the limit: %+v", rec)
	}
}

// testShareLink is a CORE-44 file share link in its real shape: the firm's host,
// /share/f/ and a base64url token of 32 bytes in the path, with no query string
// (core internal/core/file_share.go).
func testShareLink() string {
	token := sha256.Sum256([]byte(uuid.NewString()))
	return "https://firm.example/share/f/" + base64.RawURLEncoding.EncodeToString(token[:])
}

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// Carrier records: a phone.sms_received webhook whose attachments carry Zoom's
// download_url and file_url, and a send answer that repeats the send's share link,
// get a record that holds no address from the input. Each is replaced with
// [removed], listed in redacted, and payload_sha256 is the hash of the original
// bytes. signature_verified is the check made on the original bytes. The log names
// no address.
func TestCarrierRecordRemovesMediaAddresses(t *testing.T) {
	var logs bytes.Buffer
	srv := New(Config{Log: log.New(&logs, "", 0)})
	download := "https://zoom.us/v2/download/sms/" + uuid.NewString() + "?access_token=" + uuid.NewString()
	fileURL := "https://file.zoom.us/file/" + uuid.NewString()
	share := testShareLink()
	echoed := testShareLink()
	// A share link echoed in the message text, with no query string, in a webhook
	// the module redacts with no share-link list.
	echoText := "Is this the notice? " + echoed
	echo := []byte(`{"event":"phone.sms_received","event_ts":1765292645000,"payload":{"account_id":"acct","object":{"message_id":"m-3","message":"` + echoText + `","attachments":[]}}}`)
	hook := []byte(`{"event":"phone.sms_received","event_ts":1765292645000,"payload":{"account_id":"acct","object":{"message_id":"m-1","message":"",` +
		`"attachments":[{"id":"att-1","name":"photo.jpg","size":14,"type":"JPG","download_url":"` + download + `"},{"id":"att-2","type":"PNG","file_url":"` + fileURL + `"}]}}}`)
	answer := []byte(`{"message_id":"m-2","session_id":"s-2","attachments":[{"url":"` + share + `"}]}`)
	h := http.Header{"Content-Type": {"application/json"}, "X-Zm-Trackingid": {"v=2.0;rid=synthetic"}}

	for _, c := range []struct {
		name     string
		rec      *carrierRecord
		raw      []byte
		addrs    []string
		paths    []string
		verified bool
		values   []string // the original value of each [removed], when it isn't the address alone
	}{
		{"phone.sms_received", srv.webhookRecord("phone.sms_received", time.Now(), h, hook, true), hook, []string{download, fileURL},
			[]string{"payload.object.attachments[0].download_url", "payload.object.attachments[1].file_url"}, true, nil},
		{"phone.sms_received, share link in the text", srv.webhookRecord("phone.sms_received", time.Now(), h, echo, true), echo, []string{echoed},
			[]string{"payload.object.message"}, true, []string{echoText}},
		{"send answer", srv.newCarrierRecord(sourceAPIResponse, "send answer", time.Now(), h, apiResponseRecordHeaders, answer, false, []string{share}), answer, []string{share},
			[]string{"attachments[0].url"}, false, nil},
	} {
		if c.rec == nil {
			t.Fatalf("%s: no record", c.name)
		}
		body, err := base64.StdEncoding.DecodeString(c.rec.PayloadBase64)
		if err != nil || !json.Valid(body) {
			t.Fatalf("%s: payload: %v", c.name, err)
		}
		for _, a := range c.addrs {
			if strings.Contains(string(body), a) {
				t.Fatalf("%s: the record holds %s", c.name, a)
			}
		}
		if strings.Contains(string(body), "access_token") || strings.Contains(string(body), "token=") || strings.Contains(string(body), "https://") {
			t.Fatalf("%s: an address is in the record: %s", c.name, body)
		}
		if strings.Join(c.rec.Redacted, "|") != strings.Join(c.paths, "|") {
			t.Fatalf("%s: redacted %q, want %q", c.name, c.rec.Redacted, c.paths)
		}
		if c.rec.PayloadSHA256 != sha256Hex(c.raw) || c.rec.SignatureVerified != c.verified {
			t.Fatalf("%s: record %+v", c.name, c.rec)
		}
		// Every other byte is as received: putting the addresses back gives the original.
		restored := string(body)
		values := c.values
		if values == nil {
			values = c.addrs
		}
		for _, v := range values {
			restored = strings.Replace(restored, `"[removed]"`, `"`+v+`"`, 1)
		}
		if restored != string(c.raw) {
			t.Fatalf("%s: other bytes changed:\n%s\n%s", c.name, restored, c.raw)
		}
	}
	for _, a := range []string{download, fileURL, share, echoed} {
		if strings.Contains(logs.String(), a) {
			t.Fatalf("log: %s", logs.String())
		}
	}
}

// Carrier records: a body that isn't JSON gets no record, since its media
// addresses can't be found, and the log says so without the body.
func TestCarrierRecordNullWhenNotJSON(t *testing.T) {
	var logs bytes.Buffer
	srv := New(Config{Log: log.New(&logs, "", 0)})
	marker := "Avery Sample " + uuid.NewString()
	raw := []byte(`<html>` + marker + ` https://zoom.us/v2/download/sms/a?access_token=x</html>`)
	if rec := srv.webhookRecord("phone.sms_received", time.Now(), http.Header{}, raw, true); rec != nil {
		t.Fatalf("a record for a body that isn't JSON: %+v", rec)
	}
	if rec := srv.newCarrierRecord(sourceAPIResponse, "send answer", time.Now(), http.Header{}, apiResponseRecordHeaders, raw, false, nil); rec != nil {
		t.Fatalf("a send record for a body that isn't JSON: %+v", rec)
	}
	if !strings.Contains(logs.String(), "carrier record left out") || strings.Contains(logs.String(), marker) || strings.Contains(logs.String(), "access_token") {
		t.Fatalf("log: %s", logs.String())
	}
}
