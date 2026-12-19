package acceptance

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/CharitonMedia/togavsu-phone-zoom/internal/zoom"
	"github.com/CharitonMedia/togavsu/pkg/modulekit"
	"github.com/google/uuid"
)

// directContract posts a contract call straight to phone-zoom with the headers the
// core's broker would send for sender, after mutate changes them.
func (k *kit) directContract(op, sender, requestID string, input any, mutate func(http.Header, []byte)) (int, map[string]any) {
	k.t.Helper()
	body, err := json.Marshal(map[string]any{"request_id": requestID, "input": input})
	if err != nil {
		k.t.Fatal(err)
	}
	h := modulekit.SignWebhookSenderHeaders(k.moduleSecret, time.Now(), sender, body)
	if h == nil {
		h = http.Header{}
	}
	h.Set("Content-Type", "application/json")
	h.Set("X-Togavsu-Contract", zoom.SMSContract)
	h.Set("X-Togavsu-Contract-Operation", op)
	h.Set("X-Togavsu-Contract-Consumer", sender)
	if mutate != nil {
		mutate(h, body)
	}
	r := httptest.NewRequest(http.MethodPost, "/contracts/sms/"+op, bytes.NewReader(body))
	r.Header = h
	w := httptest.NewRecorder()
	k.server.Handler().ServeHTTP(w, r)
	var out map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	return w.Code, out
}

// Contract rules ("What a provider checks"), MOD-ZSM-03 and MOD-ZSM-05: a send
// whose v2 signature is missing or forged, whose sender isn't the consumer
// header, whose sender is the core, or whose contract or operation header doesn't
// match the path gets 401 and has no effect: nothing is sent and nothing stored.
func TestContractCallChecksRefuseWithNoEffect(t *testing.T) {
	k := installedSMS(t)
	input := map[string]any{"provider_number_id": firmUserNumber, "to_e164": clientNumber, "body": "Your documents are ready."}
	for _, tc := range []struct {
		name   string
		sender string
		mutate func(http.Header, []byte)
	}{
		{"missing v2 signature", smsFixtureID, func(h http.Header, _ []byte) { h.Del(modulekit.SenderSignatureHeader) }},
		{"forged v2 signature", smsFixtureID, func(h http.Header, body []byte) {
			h.Set(modulekit.SenderSignatureHeader, modulekit.SignWebhookSenderHeaders(uuid.NewString(), time.Now(), smsFixtureID, body).Get(modulekit.SenderSignatureHeader))
		}},
		{"sender relabeled", smsFixtureID, func(h http.Header, _ []byte) {
			h.Set(modulekit.SenderHeader, "documents")
			h.Set("X-Togavsu-Contract-Consumer", "documents")
		}},
		{"sender and consumer differ", smsFixtureID, func(h http.Header, _ []byte) { h.Set("X-Togavsu-Contract-Consumer", "documents") }},
		{"no consumer header", smsFixtureID, func(h http.Header, _ []byte) { h.Del("X-Togavsu-Contract-Consumer") }},
		{"sender core", smsFixtureID, func(h http.Header, body []byte) {
			for key, v := range modulekit.SignCoreWebhookHeaders(k.moduleSecret, time.Now(), body) {
				h[key] = v
			}
			h.Set("X-Togavsu-Contract-Consumer", "core")
		}},
		{"wrong contract header", smsFixtureID, func(h http.Header, _ []byte) { h.Set("X-Togavsu-Contract", "phone.provider.v1") }},
		{"wrong operation header", smsFixtureID, func(h http.Header, _ []byte) { h.Set("X-Togavsu-Contract-Operation", "numbers") }},
	} {
		code, out := k.directContract("send", tc.sender, uuid.NewString(), input, tc.mutate)
		if code != http.StatusUnauthorized {
			t.Fatalf("%s: HTTP %d %v, want 401", tc.name, code, out)
		}
	}
	if n := k.fake.SMSSendAttempts(); n != 0 {
		t.Fatalf("Zoom was asked to send %d times by refused calls", n)
	}
	if n := k.moduleCount(`SELECT count(*) FROM contract_answers`); n != 0 {
		t.Fatalf("%d answers stored for refused calls", n)
	}
	// The same call with the broker's real headers goes through.
	code, out := k.directContract("send", smsFixtureID, uuid.NewString(), input, nil)
	if code != http.StatusOK || out["ok"] != true {
		t.Fatalf("a correct call answered %d %v", code, out)
	}
}

// Contract rules ("Request envelope"), MOD-ZSM-03: an answer is stored for the
// verified sender and request_id. Another sender reusing a request_id gets its own
// send and never the first sender's stored answer.
func TestSameRequestIDFromTwoSenders(t *testing.T) {
	k := installedSMS(t)
	requestID := uuid.NewString()
	first := map[string]any{"provider_number_id": firmUserNumber, "to_e164": clientNumber, "body": "From the texting module."}
	second := map[string]any{"provider_number_id": firmQueueNumber, "to_e164": clientNumber, "body": "From another consumer."}
	codeA, a := k.directContract("send", smsFixtureID, requestID, first, nil)
	codeB, b := k.directContract("send", "texting-two", requestID, second, nil)
	if codeA != http.StatusOK || codeB != http.StatusOK || a["ok"] != true || b["ok"] != true {
		t.Fatalf("sends answered %d %v and %d %v", codeA, a, codeB, b)
	}
	idA := a["result"].(map[string]any)["provider_message_id"]
	idB := b["result"].(map[string]any)["provider_message_id"]
	if idA == idB {
		t.Fatalf("the second sender got the first sender's answer %v", a)
	}
	sent := k.fake.SentSMS()
	if len(sent) != 2 || sent[0].Message != "From the texting module." || sent[1].Message != "From another consumer." {
		t.Fatalf("sent %+v, want one text per sender", sent)
	}
	// Each sender's replay gets its own stored answer and sends nothing new.
	_, replayA := k.directContract("send", smsFixtureID, requestID, first, nil)
	_, replayB := k.directContract("send", "texting-two", requestID, second, nil)
	if mustJSON(t, replayA) != mustJSON(t, a) || mustJSON(t, replayB) != mustJSON(t, b) {
		t.Fatalf("replays answered %v and %v", replayA, replayB)
	}
	if n := len(k.fake.SentSMS()); n != 2 {
		t.Fatalf("%d texts sent after replays, want 2", n)
	}
	if n := k.moduleCount(`SELECT count(*) FROM contract_answers WHERE request_id=$1`, requestID); n != 2 {
		t.Fatalf("%d stored answers for the request_id, want one per sender", n)
	}
}

// MOD-ZSM-03 with an outage: a send whose picture was read but which Zoom
// couldn't take answers unavailable naming the outage and the spent link. The
// retry of the same request reads the link (now spent) and says why the file has
// to be attached again, instead of only "link expired". No file bytes or link
// are kept for it.
func TestSendOutageAfterMediaReadNamesTheOutage(t *testing.T) {
	k := installedSMS(t)
	link, path := k.share.Put("image/png", []byte("\x89PNG\r\n\x1a\nsynthetic-outage-photo"))
	k.share.SingleUse(path)
	requestID := uuid.NewString()
	input := map[string]any{"provider_number_id": firmUserNumber, "to_e164": clientNumber, "body": "Here is the photo.", "media": []string{link}}
	k.fake.FailOnce("/phone/sms/messages", http.StatusServiceUnavailable)
	first := k.smsCall("send", requestID, input)
	msg, _ := first["error"].(map[string]any)["message"].(string)
	if errorCode(first) != "unavailable" || !strings.Contains(msg, "Zoom is unavailable") || !strings.Contains(msg, "attach the file again") {
		t.Fatalf("first answer %v", first)
	}
	retry := k.smsCall("send", requestID, input)
	msg, _ = retry["error"].(map[string]any)["message"].(string)
	if errorCode(retry) != "not_found" || !strings.Contains(msg, "Zoom was unavailable when this text was first sent") {
		t.Fatalf("retry answer %v", retry)
	}
	// A different request whose link has simply expired keeps the plain message.
	other := k.smsCall("send", uuid.NewString(), input)
	msg, _ = other["error"].(map[string]any)["message"].(string)
	if errorCode(other) != "not_found" || strings.Contains(msg, "unavailable") {
		t.Fatalf("expired link on a new request answered %v", other)
	}
	if n := len(k.fake.SentSMS()); n != 0 {
		t.Fatalf("%d texts sent", n)
	}
	var kept string
	if err := k.ModuleDB("phone-zoom").QueryRow(`SELECT coalesce(string_agg(sender||' '||request_id, ' '),'') FROM sms_send_outages`).Scan(&kept); err != nil {
		t.Fatal(err)
	}
	if kept != smsFixtureID+" "+requestID || strings.Contains(kept, strings.TrimPrefix(path, "/share/f/")) {
		t.Fatalf("outage notes %q", kept)
	}
}

// MOD-ZSM-04 (review P2): a Zoom 404 or invalid parameter on send is not a
// carrier refusal. The answer is a plain error with Zoom's reason, no failed
// status event goes out, nothing is stored, and a later retry can send.
func TestSendNonRefusalErrorsArePlain(t *testing.T) {
	k := installedSMS(t)
	input := map[string]any{"provider_number_id": firmUserNumber, "to_e164": clientNumber, "body": "Your appointment is tomorrow."}
	for _, tc := range []struct {
		status, code  int
		message, want string
	}{
		{http.StatusNotFound, 1001, "User does not exist: zu_jordan_testwell.", "not_found"},
		{http.StatusBadRequest, 300, "Invalid to_members phone number.", "invalid_input"},
	} {
		k.fake.RefuseSMS(firmUserNumber, tc.status, tc.code, tc.message)
		requestID := uuid.NewString()
		out := k.smsCall("send", requestID, input)
		msg, _ := out["error"].(map[string]any)["message"].(string)
		if errorCode(out) != tc.want || !strings.Contains(msg, tc.message) {
			t.Fatalf("HTTP %d code %d answered %v, want %s with Zoom's reason", tc.status, tc.code, out, tc.want)
		}
		k.fake.RefuseSMS(firmUserNumber, 0, 0, "")
		if ok := result(t, k.smsCall("send", requestID, input)); ok["status"] != "queued" {
			t.Fatalf("retry after HTTP %d answered %v", tc.status, ok)
		}
	}
	k.drainSMS()
	k.DeliverEvents()
	if n := len(k.sms.Events(zoom.SMSEventStatus)); n != 0 {
		t.Fatalf("%d status events for errors that aren't refusals", n)
	}
	if n := k.moduleCount(`SELECT count(*) FROM webhook_inbox WHERE event_name=$1`, zoom.SMSRefusedEvent); n != 0 {
		t.Fatalf("%d refusal rows queued", n)
	}
}

// MOD-ZSM-04 with two senders: refusals of the same request_id from two
// consumers are two failed statuses with two ids, not one swallowed as a duplicate.
func TestRefusalIDsAreKeyedToTheSender(t *testing.T) {
	k := installedSMS(t)
	k.fake.RefuseSMS(firmUserNumber, http.StatusBadRequest, 33114, "The sender number is not registered for business texting (10DLC).")
	requestID := uuid.NewString()
	input := map[string]any{"provider_number_id": firmUserNumber, "to_e164": clientNumber, "body": "Reminder."}
	_, a := k.directContract("send", smsFixtureID, requestID, input, nil)
	_, b := k.directContract("send", "texting-two", requestID, input, nil)
	idA := a["result"].(map[string]any)["provider_message_id"]
	idB := b["result"].(map[string]any)["provider_message_id"]
	if idA == idB || a["result"].(map[string]any)["status"] != "failed" || b["result"].(map[string]any)["status"] != "failed" {
		t.Fatalf("refusals answered %v and %v", a, b)
	}
	if n := k.moduleCount(`SELECT count(*) FROM webhook_inbox WHERE event_name=$1`, zoom.SMSRefusedEvent); n != 2 {
		t.Fatalf("%d refusal rows queued, want one per sender", n)
	}
}

// PRD 8.12 (inbox kept 30 days) and review P2, MOD-ZSM-02: text rows, with their
// bodies, numbers and Zoom attachment addresses, are deleted after
// sms_inbox_days (default 30). Newer text rows and call rows stay.
func TestSMSInboxRowsPurgedAfterRetention(t *testing.T) {
	k := installedSMS(t)
	attachment := map[string]any{"id": "att-old", "download_url": k.fake.URL + "/sms/attachments/att-old", "type": "image/png"}
	k.want(k.postZoomSigned(smsWebhook("phone.sms_received", inboundObject(k, "msg-old", attachment), time.Now().UnixMilli())), http.StatusOK)
	k.want(k.postZoomSigned(smsWebhook("phone.sms_received", inboundObject(k, "msg-new"), time.Now().UnixMilli())), http.StatusOK)
	call, _ := json.Marshal(zoomEvent("phone.callee_call_log_completed", map[string]any{"user_id": jordanZoomUserID, "call_logs": []any{map[string]any{"id": "log-old", "call_id": "call-old"}}}))
	k.want(k.postZoomSigned(call), http.StatusOK)
	k.drainSMS()
	db := k.ModuleDB("phone-zoom")
	for _, q := range []string{
		`UPDATE webhook_inbox SET received_at=now()-interval '31 days' WHERE payload->'payload'->'object'->>'message_id'='msg-old'`,
		`UPDATE webhook_inbox SET received_at=now()-interval '31 days' WHERE event_name='phone.callee_call_log_completed'`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	if n := k.moduleCount(`SELECT count(*) FROM artifact_locations WHERE ref='sms-attachment:att-old'`); n != 1 {
		t.Fatalf("attachment address not stored before the purge (%d)", n)
	}
	n, err := k.server.PurgeSMSInbox(context.Background())
	if err != nil || n != 1 {
		t.Fatalf("purged %d rows, %v; want 1", n, err)
	}
	if n := k.moduleCount(`SELECT count(*) FROM webhook_inbox WHERE payload::text LIKE '%msg-old%' OR payload::text LIKE '%att-old%'`); n != 0 {
		t.Fatalf("%d old text rows kept", n)
	}
	if n := k.moduleCount(`SELECT count(*) FROM artifact_locations WHERE ref='sms-attachment:att-old'`); n != 0 {
		t.Fatal("the old text's attachment address was kept")
	}
	if n := k.moduleCount(`SELECT count(*) FROM webhook_inbox WHERE payload::text LIKE '%msg-new%'`); n != 1 {
		t.Fatalf("the newer text row is gone (%d)", n)
	}
	if n := k.moduleCount(`SELECT count(*) FROM webhook_inbox WHERE event_name='phone.callee_call_log_completed'`); n != 1 {
		t.Fatal("a call row was purged with the texts")
	}
	// A shorter setting purges the newer row too.
	k.Admin.Must(http.StatusOK, "PUT", "/api/v1/modules/phone-zoom/settings", map[string]string{"sms_inbox_days": "1"})
	if _, err := db.Exec(`UPDATE webhook_inbox SET received_at=now()-interval '2 days' WHERE payload::text LIKE '%msg-new%'`); err != nil {
		t.Fatal(err)
	}
	if n, err := k.server.PurgeSMSInbox(context.Background()); err != nil || n != 1 {
		t.Fatalf("purged %d rows, %v with a 1-day setting", n, err)
	}
}

// Review P2: the setup form carries sms_inbox_days with its label, help text and
// default 30, saves it with exactly the fields it renders, and refuses 0 in a
// plain sentence.
func TestSetupSavesSMSInboxDays(t *testing.T) {
	k := installedSMS(t)
	token := k.ContextFor("admin", "phone-zoom", "")
	page := k.want(k.Admin.Raw("GET", "/m/phone-zoom/setup", nil, "X-Togavsu-Context-Token", token), http.StatusOK)
	if !strings.Contains(page.Body, "Days to keep texts in the Zoom inbox") || !strings.Contains(page.Body, "inbox after this many days.") {
		t.Fatal("setup has no label or help text for sms_inbox_days")
	}
	// The settings form, not the setup bar's layout forms above it.
	action := regexp.MustCompile(`(?s)<form method="post" action="([^"]+/api/settings)">(.*?)</form>`).FindStringSubmatch(page.Body)
	if len(action) != 3 {
		t.Fatal("setup has no settings form")
	}
	form := url.Values{}
	for _, input := range regexp.MustCompile(`<input([^>]*)>`).FindAllStringSubmatch(action[2], -1) {
		name := regexp.MustCompile(`name="([^"]*)"`).FindStringSubmatch(input[1])
		if len(name) != 2 {
			continue
		}
		value := ""
		if v := regexp.MustCompile(`value="([^"]*)"`).FindStringSubmatch(input[1]); len(v) == 2 {
			value = htmlUnescape(v[1])
		}
		form.Set(name[1], value)
	}
	if form.Get("sms_inbox_days") != "30" {
		t.Fatalf("sms_inbox_days shows %q, want the default 30", form.Get("sms_inbox_days"))
	}
	form.Set("sms_inbox_days", "45")
	k.want(k.Admin.Raw("POST", action[1], []byte(form.Encode()), "Content-Type", "application/x-www-form-urlencoded", "X-CSRF-Token", ""), http.StatusSeeOther)
	values := k.ModuleClient("phone-zoom").Must(http.StatusOK, "GET", "/api/v1/modules/phone-zoom/settings", nil)
	if !regexp.MustCompile(`"key":"sms_inbox_days"[^}]*"value":"45"`).MatchString(values.Body) && !regexp.MustCompile(`"value":"45"[^}]*"key":"sms_inbox_days"`).MatchString(values.Body) {
		t.Fatalf("sms_inbox_days not saved: %s", values.Body)
	}
	bad := url.Values{"csrf": {form.Get("csrf")}, "context": {token}, "sms_inbox_days": {"0"}}
	if r := k.Admin.Raw("POST", action[1], []byte(bad.Encode()), "Content-Type", "application/x-www-form-urlencoded", "X-CSRF-Token", ""); r.Code != http.StatusUnprocessableEntity || !strings.Contains(r.Body, "sms_inbox_days must be a positive whole number") {
		t.Fatalf("zero days: %d %s", r.Code, r.Body)
	}
}

// MOD-ZSM-02 (review P2): a group text whose first recipient is another outside
// number becomes message.received on the firm's SMS-enabled number. If Zoom's
// number list can't be read, the row waits and nothing is guessed.
func TestGroupTextNamesTheFirmNumber(t *testing.T) {
	k := installedSMS(t)
	obj := inboundObject(k, "msg-group")
	obj["to_members"] = []any{
		map[string]any{"display_name": "Riley Placeholder", "phone_number": "+15555550107"},
		map[string]any{"display_name": "Front desk", "phone_number": firmQueueNumber},
	}
	obj["owner"] = map[string]any{"type": "callQueue", "id": frontDeskQueueID}
	k.fake.FailOnce("/phone/numbers", http.StatusServiceUnavailable)
	k.want(k.postZoomSigned(smsWebhook("phone.sms_received", obj, time.Now().UnixMilli())), http.StatusOK)
	k.drainSMS()
	k.DeliverEvents()
	if n := len(k.sms.Events(zoom.SMSEventReceived)); n != 0 {
		t.Fatalf("%d events sent while the firm's numbers couldn't be read", n)
	}
	if n := k.moduleCount(`SELECT count(*) FROM webhook_inbox WHERE event_name='phone.sms_received' AND status='failed'`); n != 1 {
		t.Fatalf("%d rows waiting for a retry, want 1", n)
	}
	if _, err := k.ModuleDB("phone-zoom").Exec(`UPDATE webhook_inbox SET next_attempt_at=now()`); err != nil {
		t.Fatal(err)
	}
	k.drainSMS()
	got := k.waitSMS(zoom.SMSEventReceived, 1)
	data, _ := got[0]["data"].(map[string]any)
	if data["provider_number_id"] != firmQueueNumber || data["to_e164"] != firmQueueNumber || data["from_e164"] != clientNumber {
		t.Fatalf("group text data %v", data)
	}
}
