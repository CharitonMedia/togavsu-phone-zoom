package acceptance

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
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
