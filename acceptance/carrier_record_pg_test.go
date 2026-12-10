package acceptance

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	phonezoom "github.com/CharitonMedia/togavsu-phone-zoom"
	"github.com/CharitonMedia/togavsu-phone-zoom/internal/zoom"
	"github.com/google/uuid"
)

// Carrier records (sms.provider.v1): every
// text keeps Zoom's own transmission data.

func carrierRecordOf(t *testing.T, m map[string]any) (rec map[string]any, present bool) {
	t.Helper()
	v, present := m["carrier_record"]
	if !present || v == nil {
		return nil, present
	}
	rec, ok := v.(map[string]any)
	if !ok {
		t.Fatalf("carrier_record is not an object: %v", v)
	}
	return rec, true
}

func recordPayload(t *testing.T, rec map[string]any) []byte {
	t.Helper()
	b, err := base64.StdEncoding.DecodeString(rec["payload_base64"].(string))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// recordHeaders checks that a record holds only the allowed headers.
func recordHeaders(t *testing.T, rec map[string]any, allowed ...string) map[string]string {
	t.Helper()
	ok := map[string]bool{}
	for _, a := range allowed {
		ok[a] = true
	}
	raw, _ := rec["headers"].(map[string]any)
	out := map[string]string{}
	for k, v := range raw {
		if !ok[k] {
			t.Fatalf("header %q in the record: %v", k, raw)
		}
		out[k] = v.(string)
	}
	return out
}

// recordHash checks payload_sha256 is the hash of the original bytes and returns
// the record's redacted paths.
func recordHash(t *testing.T, rec map[string]any, original []byte) []string {
	t.Helper()
	sum := sha256.Sum256(original)
	if rec["payload_sha256"] != hex.EncodeToString(sum[:]) {
		t.Fatalf("payload_sha256 %v isn't the hash of the original bytes", rec["payload_sha256"])
	}
	list, ok := rec["redacted"].([]any)
	if !ok {
		t.Fatalf("redacted isn't a list: %v", rec["redacted"])
	}
	out := make([]string, 0, len(list))
	for _, p := range list {
		out = append(out, p.(string))
	}
	return out
}

// storedRecordPayloads decodes the payload of every record waiting in
// carrier_records, so a check sees the bytes and not their base64.
func storedRecordPayloads(t *testing.T, k *kit) []string {
	t.Helper()
	rows, err := k.ModuleDB(phonezoom.ID).Query(`SELECT record->>'payload_base64' FROM carrier_records`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var b64 string
		if err := rows.Scan(&b64); err != nil {
			t.Fatal(err)
		}
		b, err := base64.StdEncoding.DecodeString(b64)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, string(b))
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// jsonString is s as encoding/json writes it, which escapes & as \u0026.
func jsonString(t *testing.T, s string) string {
	t.Helper()
	b, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func rfc3339(t *testing.T, what string, v any) time.Time {
	t.Helper()
	s, _ := v.(string)
	at, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		t.Fatalf("%s %q isn't RFC 3339: %v", what, s, err)
	}
	return at
}

var zoomWebhookHeaders = []string{"x-zm-signature", "x-zm-request-timestamp", "content-type", "date", "x-zm-trackingid"}

// MOD-ZSM-02 with carrier records: a signed picture-only text becomes
// message.received with body "" and its carrier record: the webhook bytes with
// the attachment's download_url replaced by [removed] and every other byte as
// received, redacted naming payload.object.attachments[0].download_url,
// payload_sha256 the hash of the original bytes, Zoom's signing headers only
// (Zoom's verification token in Authorization and a cookie are absent), and
// signature_verified true from the check on the original bytes. The stored record
// is already redacted, and it isn't kept once the event has gone out.
func TestCarrierRecordOnReceivedPictureOnly(t *testing.T) {
	k := installedSMS(t)
	att := map[string]any{"id": "att-avery-photo", "name": "photo.png", "size": 9, "type": "PNG", "download_url": k.fake.SMSAttachmentURL("att-avery-photo")}
	obj := inboundObject(k, "msg-picture-only", att)
	delete(obj, "message")
	body := smsWebhook("phone.sms_received", obj, time.Now().UnixMilli())
	ts := strconv.FormatInt(time.Now().UTC().Unix(), 10)
	sig := signZoom(body, k.creds.WebhookSecret, ts)
	token, cookie := uuid.NewString(), uuid.NewString()
	k.want(k.NewClient().Raw("POST", "/hooks/"+phonezoom.ID+"/zoom", body,
		"Content-Type", "application/json", "x-zm-signature", sig, "x-zm-request-timestamp", ts,
		"x-zm-trackingid", "v=2.0;clid=us06;rid=WEB_synthetic", "Authorization", token, "Cookie", "session="+cookie), http.StatusOK)
	download := att["download_url"].(string)
	stored := storedRecordPayloads(t, k)
	if len(stored) != 1 || strings.Contains(stored[0], download) || !strings.Contains(stored[0], `"download_url":"[removed]"`) {
		t.Fatalf("the stored carrier record isn't redacted: %q", stored)
	}
	k.drainSMS()
	got := k.waitSMS(zoom.SMSEventReceived, 1)
	data := got[0]["data"].(map[string]any)
	text, hasBody := data["body"]
	refs, isList := data["media_refs"].([]any)
	if !hasBody || text != "" || !isList || len(refs) != 1 {
		t.Fatalf("picture-only text: %v", data)
	}
	rec, present := carrierRecordOf(t, data)
	if !present || rec == nil {
		t.Fatalf("no carrier record: %v", data)
	}
	payload := recordPayload(t, rec)
	if strings.Contains(string(payload), download) || strings.Contains(string(payload), "/download/") {
		t.Fatalf("the record holds the attachment address: %s", payload)
	}
	if !bytes.Equal(payload, bytes.Replace(body, []byte(jsonString(t, download)), []byte(`"[removed]"`), 1)) {
		t.Fatalf("the record's payload isn't the webhook bytes with only the address removed:\n%s", payload)
	}
	if paths := recordHash(t, rec, body); len(paths) != 1 || paths[0] != "payload.object.attachments[0].download_url" {
		t.Fatalf("redacted: %q", paths)
	}
	h := recordHeaders(t, rec, zoomWebhookHeaders...)
	if h["x-zm-signature"] != sig || h["x-zm-request-timestamp"] != ts || !strings.HasPrefix(h["content-type"], "application/json") {
		t.Fatalf("headers: %v", h)
	}
	if rec["source"] != "webhook" || rec["signature_verified"] != true {
		t.Fatalf("record: %v", rec)
	}
	rfc3339(t, "received_at", rec["received_at"])
	all := mustJSON(t, got)
	for _, secret := range []string{token, cookie} {
		if strings.Contains(all, secret) || strings.Contains(k.logs.String(), secret) {
			t.Fatal("a credential the sender added reached the event or the log")
		}
	}
	if n := k.moduleCount(`SELECT count(*) FROM carrier_records`); n != 0 {
		t.Fatalf("%d carrier records kept after the event went out", n)
	}
}

// The inbox keeps no attachment address: a signed text whose attachments carry
// Zoom's download_url and file_url is stored in webhook_inbox with each attachment
// kept but its addresses taken out, and the address the media operation needs is
// in artifact_locations, the one copy. A repeat of the same bytes still dedupes,
// the text goes out with its media_ref, the media operation fetches the picture
// from artifact_locations, and the purge after sms_inbox_days removes that copy
// by the attachment's id.
func TestInboxKeepsNoAttachmentAddress(t *testing.T) {
	k := installedSMS(t)
	download := k.fake.SMSAttachmentURL("att-inbox-photo")
	fileURL := k.fake.URL + "/v2/files/att-inbox-photo?access_token=" + uuid.NewString()
	att := map[string]any{"id": "att-inbox-photo", "name": "photo.png", "size": 9, "type": "PNG", "download_url": download, "file_url": fileURL}
	body := smsWebhook("phone.sms_received", inboundObject(k, "msg-inbox-photo", att), time.Now().UnixMilli())
	k.want(k.postZoomSigned(body), http.StatusOK)
	k.want(k.postZoomSigned(body), http.StatusOK)
	if n := k.moduleCount(`SELECT count(*) FROM webhook_inbox WHERE event_name='phone.sms_received'`); n != 1 {
		t.Fatalf("%d inbox rows for one delivery and its repeat", n)
	}
	var stored string
	if err := k.ModuleDB(phonezoom.ID).QueryRow(`SELECT payload::text FROM webhook_inbox WHERE event_name='phone.sms_received'`).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	for _, gone := range []string{download, fileURL, "download_url", "file_url", "access_token", k.fake.URL} {
		if strings.Contains(stored, gone) {
			t.Fatalf("the inbox payload holds %q: %s", gone, stored)
		}
	}
	if !strings.Contains(stored, `"att-inbox-photo"`) || !strings.Contains(stored, `"photo.png"`) || !strings.Contains(stored, "msg-inbox-photo") {
		t.Fatalf("the inbox payload lost the attachment or the text: %s", stored)
	}
	var location string
	if err := k.ModuleDB(phonezoom.ID).QueryRow(`SELECT download_url FROM artifact_locations WHERE ref='sms-attachment:att-inbox-photo'`).Scan(&location); err != nil || location != download {
		t.Fatalf("artifact_locations holds %q, %v; want the download_url", location, err)
	}

	k.drainSMS()
	got := k.waitSMS(zoom.SMSEventReceived, 1)
	data := got[0]["data"].(map[string]any)
	if refs, _ := data["media_refs"].([]any); len(refs) != 1 || refs[0] != "sms-attachment:att-inbox-photo" {
		t.Fatalf("media_refs %v", data["media_refs"])
	}
	png := []byte("\x89PNG\r\n\x1a\nsynthetic-inbox-photo")
	k.fake.SetSMSAttachment("att-inbox-photo", "image/png", png)
	media := result(t, k.smsCall("media", uuid.NewString(), map[string]any{"media_ref": "sms-attachment:att-inbox-photo"}))
	if media["content_type"] != "image/png" || media["bytes_base64"] != base64.StdEncoding.EncodeToString(png) {
		t.Fatalf("media %v", media)
	}

	if _, err := k.ModuleDB(phonezoom.ID).Exec(`UPDATE webhook_inbox SET received_at=now()-interval '31 days' WHERE event_name='phone.sms_received'`); err != nil {
		t.Fatal(err)
	}
	if n, err := k.server.PurgeSMSInbox(context.Background()); err != nil || n != 1 {
		t.Fatalf("purged %d rows, %v; want 1", n, err)
	}
	if n := k.moduleCount(`SELECT count(*) FROM artifact_locations WHERE ref='sms-attachment:att-inbox-photo'`); n != 0 {
		t.Fatal("the purge kept the attachment address")
	}
}

// MOD-ZSM-03 with carrier records: send's result carries Zoom's answer as received
// (api_response, signature_verified false, only content-type, date and the
// tracking id), a repeat answers the same record, and phone.sms_sent becomes
// message.status with status_at and its webhook's record. A status webhook with
// no Zoom time gets the receive time.
func TestCarrierRecordOnSendAndStatus(t *testing.T) {
	k := installedSMS(t)
	requestID := uuid.NewString()
	input := map[string]any{"provider_number_id": firmUserNumber, "to_e164": clientNumber, "body": "Your hearing in Testcounty is set. Jordan Testwell"}
	first := k.smsCall("send", requestID, input)
	res := result(t, first)
	rec, present := carrierRecordOf(t, res)
	if !present || rec == nil {
		t.Fatalf("send has no carrier record: %v", res)
	}
	answers := k.fake.SMSSendAnswers()
	if len(answers) != 1 || !bytes.Equal(recordPayload(t, rec), answers[0]) {
		t.Fatal("the send record isn't the fake's answer")
	}
	if paths := recordHash(t, rec, answers[0]); len(paths) != 0 {
		t.Fatalf("a send answer without media has redacted %q", paths)
	}
	h := recordHeaders(t, rec, "content-type", "date", "x-zm-trackingid")
	if h["content-type"] != "application/json" || h["date"] == "" || h["x-zm-trackingid"] == "" {
		t.Fatalf("send headers: %v", h)
	}
	if rec["source"] != "api_response" || rec["signature_verified"] != false {
		t.Fatalf("send record: %v", rec)
	}
	rfc3339(t, "received_at", rec["received_at"])
	if replay := k.smsCall("send", requestID, input); mustJSON(t, replay) != mustJSON(t, first) {
		t.Fatalf("replay answered %v", replay)
	}

	id := res["provider_message_id"].(string)
	sentObj := map[string]any{
		"message_id": id, "message": input["body"], "date_time": "2026-12-09T15:10:00Z",
		"sender":     map[string]any{"id": jordanZoomUserID, "phone_number": firmUserNumber},
		"to_members": []any{map[string]any{"phone_number": clientNumber}},
	}
	sentHook := smsWebhook("phone.sms_sent", sentObj, time.Now().UnixMilli())
	k.want(k.postZoomSigned(sentHook), http.StatusOK)
	k.drainSMS()
	d := k.waitSMS(zoom.SMSEventStatus, 1)[0]["data"].(map[string]any)
	if d["status"] != "delivered" || d["status_at"] != "2026-12-09T15:10:00Z" {
		t.Fatalf("status: %v", d)
	}
	srec, present := carrierRecordOf(t, d)
	if !present || srec == nil || !bytes.Equal(recordPayload(t, srec), sentHook) || srec["signature_verified"] != true || srec["source"] != "webhook" {
		t.Fatalf("status record: %v", d["carrier_record"])
	}
	recordHeaders(t, srec, zoomWebhookHeaders...)
	if paths := recordHash(t, srec, sentHook); len(paths) != 0 {
		t.Fatalf("a status webhook without media has redacted %q", paths)
	}

	// No date_time and no event_ts: status_at is when the webhook arrived.
	before := time.Now().Add(-time.Second)
	noTime := smsWebhook("phone.sms_sent_failed", map[string]any{"message_id": "msg-no-time", "error_code": "4750", "error_message": "Carrier rejected the message."}, 0)
	k.want(k.postZoomSigned(noTime), http.StatusOK)
	k.drainSMS()
	d2 := k.waitSMS(zoom.SMSEventStatus, 2)[1]["data"].(map[string]any)
	if at := rfc3339(t, "status_at", d2["status_at"]); at.Before(before) || at.After(time.Now().Add(time.Second)) {
		t.Fatalf("status_at %v isn't the receive time", d2["status_at"])
	}
	if r2, _ := carrierRecordOf(t, d2); r2 == nil || !bytes.Equal(recordPayload(t, r2), noTime) {
		t.Fatalf("failed status record: %v", d2["carrier_record"])
	}
}

// MOD-ZSM-04 with carrier records: a refused send's result carries Zoom's refusal
// answer. Its message.status has no webhook behind it, so carrier_record is null
// and status_at is when the module got the refusal.
func TestCarrierRecordOnRefusal(t *testing.T) {
	k := installedSMS(t)
	k.fake.RefuseSMS(firmUserNumber, http.StatusBadRequest, 33114, "The sender number is not registered for business texting (10DLC).")
	res := result(t, k.smsCall("send", uuid.NewString(), map[string]any{"provider_number_id": firmUserNumber, "to_e164": clientNumber, "body": "Reminder from Example Law LLC"}))
	rec, _ := carrierRecordOf(t, res)
	answers := k.fake.SMSSendAnswers()
	if res["status"] != "failed" || rec == nil || len(answers) != 1 || !bytes.Equal(recordPayload(t, rec), answers[0]) || rec["source"] != "api_response" {
		t.Fatalf("refused send: %v", res)
	}
	k.drainSMS()
	d := k.waitSMS(zoom.SMSEventStatus, 1)[0]["data"].(map[string]any)
	if r, present := carrierRecordOf(t, d); !present || r != nil {
		t.Fatalf("refusal status carrier_record: %v", d)
	}
	rfc3339(t, "status_at", d["status_at"])
}

// Carrier records and share links: phone-zoom reads each share link itself and
// uploads the bytes to Zoom, so Zoom's answer to a send with a picture never holds
// the link. The record is Zoom's answer with redacted [], and the link is in no
// response, event, table or log.
func TestCarrierRecordSendWithPicture(t *testing.T) {
	k := installedSMS(t)
	link, path := k.share.Put("image/png", []byte("\x89PNG\r\n\x1a\nsynthetic-notice-photo"))
	first := k.smsCall("send", uuid.NewString(), map[string]any{"provider_number_id": firmUserNumber, "to_e164": clientNumber, "body": "The notice", "media": []string{link}})
	res := result(t, first)
	rec, present := carrierRecordOf(t, res)
	if !present || rec == nil {
		t.Fatalf("send has no carrier record: %v", res)
	}
	answers := k.fake.SMSSendAnswers()
	if len(answers) != 1 || !bytes.Equal(recordPayload(t, rec), answers[0]) {
		t.Fatal("the send record isn't the fake's answer")
	}
	if paths := recordHash(t, rec, answers[0]); len(paths) != 0 {
		t.Fatalf("redacted %q", paths)
	}
	if hits := k.share.Hits(path); hits != 1 {
		t.Fatalf("share link read %d times, want once", hits)
	}
	if all := mustJSON(t, first); strings.Contains(all, link) || strings.Contains(k.logs.String(), link) || strings.Contains(string(recordPayload(t, rec)), link) {
		t.Fatal("the share link got out")
	}
}

// Carrier records: a webhook body over 256 KiB goes out with carrier_record null,
// and the log says so without the body.
func TestCarrierRecordNullOverLimit(t *testing.T) {
	k := installedSMS(t)
	marker := "Avery Sample " + uuid.NewString()
	obj := inboundObject(k, "msg-long")
	obj["message"] = marker + " " + strings.Repeat("long letter ", 300*1024/12)
	body := smsWebhook("phone.sms_received", obj, time.Now().UnixMilli())
	if len(body) <= 256*1024 {
		t.Fatalf("the webhook is only %d bytes", len(body))
	}
	k.want(k.postZoomSigned(body), http.StatusOK)
	k.drainSMS()
	d := k.waitSMS(zoom.SMSEventReceived, 1)[0]["data"].(map[string]any)
	if rec, present := carrierRecordOf(t, d); !present || rec != nil {
		t.Fatalf("carrier_record over the limit: present %v", present)
	}
	if !strings.HasPrefix(d["body"].(string), marker) {
		t.Fatal("the text itself didn't come through")
	}
	if !strings.Contains(k.logs.String(), "carrier record left out") || strings.Contains(k.logs.String(), marker) {
		t.Fatalf("log: %s", k.logs.String())
	}
}
