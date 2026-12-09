package phonezoom

import (
	"bytes"
	"encoding/base64"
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
	if rec := srv.newCarrierRecord(sourceWebhook, "phone.sms_received webhook", time.Now(), http.Header{}, webhookRecordHeaders, over, true); rec != nil {
		t.Fatal("a record over the limit")
	}
	if !strings.Contains(logs.String(), "carrier record left out") || strings.Contains(logs.String(), marker) {
		t.Fatalf("log: %s", logs.String())
	}
	if rec := srv.newCarrierRecord(sourceAPIResponse, "send answer", time.Now(), http.Header{}, apiResponseRecordHeaders, bytes.Repeat([]byte("x"), 256*1024), false); rec == nil || rec.SignatureVerified {
		t.Fatalf("a body at the limit: %+v", rec)
	}
}
