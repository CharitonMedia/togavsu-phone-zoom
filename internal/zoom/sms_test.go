package zoom

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

// MOD-ZSM-02: an inbound text maps to one message.received with the contract's fields.
func TestMapSMSReceived(t *testing.T) {
	full := wrap("phone.sms_received", map[string]any{
		"message_id": "msg-1",
		"message":    "Hi, this is Avery Sample.",
		"date_time":  "2026-12-09T15:04:05Z",
		"sender":     map[string]any{"phone_number": "+15555550100"},
		"to_members": []any{map[string]any{"phone_number": "+15555550101"}},
		"attachments": []any{
			map[string]any{"id": "att-1", "download_url": "https://zoom.example.test/sms/att-1"},
			map[string]any{"id": "att-2"},
		},
	})
	got := MapSMSEvents("phone.sms_received", full)
	if len(got) != 1 || got[0].Type != SMSEventReceived || got[0].Key != "received:msg-1" {
		t.Fatalf("events %+v", got)
	}
	d := got[0].Data
	want := map[string]any{
		"provider": ProviderID, "provider_message_id": "msg-1", "provider_number_id": "+15555550101",
		"from_e164": "+15555550100", "to_e164": "+15555550101", "body": "Hi, this is Avery Sample.",
		"received_at": "2026-12-09T15:04:05Z",
	}
	for k, v := range want {
		if d[k] != v {
			t.Errorf("%s = %v, want %v", k, d[k], v)
		}
	}
	if !reflect.DeepEqual(d["media_refs"], []string{"sms-attachment:att-1", "sms-attachment:att-2"}) {
		t.Errorf("media_refs %v", d["media_refs"])
	}
	urls := SMSAttachmentURLs("phone.sms_received", full)
	if len(urls) != 1 || urls["sms-attachment:att-1"] != "https://zoom.example.test/sms/att-1" {
		t.Errorf("attachment addresses %v", urls)
	}
	for _, v := range d {
		if s, ok := v.(string); ok && s == "https://zoom.example.test/sms/att-1" {
			t.Error("the Zoom download address crossed the contract")
		}
	}
}

func TestMapSMSReceivedFallsBackToEventTime(t *testing.T) {
	full := wrap("phone.sms_received", map[string]any{
		"message_id": "msg-2",
		"sender":     map[string]any{"phone_number": "+15555550100"},
		"owner":      map[string]any{"phone_number": "+15555550103"},
	})
	full["event_ts"] = float64(1788271200000)
	d := MapSMSEvents("phone.sms_received", full)[0].Data
	if d["received_at"] != "2026-09-01T14:00:00Z" || d["to_e164"] != "+15555550103" {
		t.Fatalf("data %v", d)
	}
	if refs, _ := d["media_refs"].([]string); refs == nil || len(refs) != 0 {
		t.Fatalf("media_refs %v, want an empty list", d["media_refs"])
	}
}

// MOD-ZSM-03 and MOD-ZSM-04: Zoom's sent and failed events, and the module's own
// refusal row, map to message.status.
func TestMapSMSStatus(t *testing.T) {
	cases := []struct {
		event      string
		obj        map[string]any
		status     string
		code, text any
	}{
		{"phone.sms_sent", map[string]any{"message_id": "m"}, "delivered", nil, nil},
		{"phone.sms_sent", map[string]any{"message_id": "m", "status": "Sent"}, "sent", nil, nil},
		{"phone.sms_sent", map[string]any{"message_id": "m", "delivery_status": "undelivered", "error_code": "30003", "error_message": "Unreachable handset."}, "undelivered", "30003", "Unreachable handset."},
		{"phone.sms_sent_failed", map[string]any{"message_id": "m", "error_code": "4750", "error_message": "Carrier rejected the message."}, "failed", "4750", "Carrier rejected the message."},
		{"phone.sms_sent_failed", map[string]any{"message_id": "m"}, "failed", nil, nil},
		{SMSRefusedEvent, map[string]any{"provider_message_id": "m", "error_code": "33114", "error_text": "Not registered."}, "failed", "33114", "Not registered."},
	}
	for _, c := range cases {
		got := MapSMSEvents(c.event, wrap(c.event, c.obj))
		if len(got) != 1 || got[0].Type != SMSEventStatus || got[0].Key != "status:m:"+c.status {
			t.Fatalf("%s %v: %+v", c.event, c.obj, got)
		}
		d := got[0].Data
		if d["provider_message_id"] != "m" || d["status"] != c.status || d["error_code"] != c.code || d["error_text"] != c.text || d["cost"] != nil || d["currency"] != nil {
			t.Errorf("%s %v: %v", c.event, c.obj, d)
		}
	}
	for _, event := range []string{"phone.sms_received", "phone.sms_sent", "phone.sms_sent_failed", SMSRefusedEvent} {
		if got := MapSMSEvents(event, wrap(event, map[string]any{})); got != nil {
			t.Errorf("%s with no message id mapped to %v", event, got)
		}
	}
	if !IsSMSEvent("phone.sms_sent") || IsSMSEvent("phone.callee_ended") {
		t.Error("IsSMSEvent")
	}
}

// PRD 9.2: the texting scopes sit beside the call scopes, and every texting
// webhook event is one the mapper handles.
func TestSMSScopesAndEvents(t *testing.T) {
	if len(SMSScopes) == 0 || len(SMSEventScopes) == 0 {
		t.Fatal("no texting scopes")
	}
	for _, e := range SMSWebhookEvents {
		if !IsSMSEvent(e) {
			t.Errorf("%s is not a texting event", e)
		}
		if MapSMSEvents(e, wrap(e, map[string]any{"message_id": "m"})) == nil {
			t.Errorf("%s maps to nothing", e)
		}
	}
	for _, e := range WebhookEvents {
		if IsSMSEvent(e) {
			t.Errorf("call event list holds texting event %s", e)
		}
	}
}

// MOD-ZSM-02 (review P2): in a group text the first recipient may be another
// outside number. provider_number_id is the recipient that is a firm SMS number,
// else the session owner's, else the first.
func TestGroupTextPicksTheFirmNumber(t *testing.T) {
	obj := func(owner map[string]any, members ...map[string]any) map[string]any {
		list := make([]any, 0, len(members))
		for _, m := range members {
			list = append(list, m)
		}
		return wrap("phone.sms_received", map[string]any{
			"message_id": "msg-group", "sender": map[string]any{"phone_number": "+15555550100"},
			"to_members": list, "owner": owner,
		})
	}
	outside := map[string]any{"phone_number": "+15555550107"}
	firmUser := map[string]any{"id": "zu_jordan_testwell", "phone_number": "+15555550101"}
	queue := map[string]any{"phone_number": "+15555550103"}
	firm := func(n string) bool { return n == "+15555550101" || n == "+15555550103" }
	for _, tc := range []struct {
		name   string
		full   map[string]any
		isFirm func(string) bool
		want   string
	}{
		{"firm number listed second", obj(map[string]any{"type": "callQueue", "id": "cq_front_desk"}, outside, queue), firm, "+15555550103"},
		{"owner's entry without the number list", obj(map[string]any{"type": "user", "id": "zu_jordan_testwell"}, outside, firmUser), nil, "+15555550101"},
		{"no match falls back to the first", obj(map[string]any{"type": "user"}, outside, queue), func(string) bool { return false }, "+15555550107"},
	} {
		if !GroupText("phone.sms_received", tc.full) {
			t.Fatalf("%s: not read as a group text", tc.name)
		}
		d := MapSMSEventsFor("phone.sms_received", tc.full, tc.isFirm)[0].Data
		if d["provider_number_id"] != tc.want || d["to_e164"] != tc.want {
			t.Errorf("%s: provider_number_id %v, want %s", tc.name, d["provider_number_id"], tc.want)
		}
	}
	if GroupText("phone.sms_received", obj(nil, queue)) {
		t.Error("a one-recipient text read as a group text")
	}
}

// Carrier records: message.status carries Zoom's own time for the status as
// status_at, date_time first and then event_ts, and "" when Zoom gives neither,
// so the module fills in the webhook's receive time. A refusal Zoom answered at
// once has no Zoom time.
func TestMapSMSStatusAtCarrierRecord(t *testing.T) {
	withTime := wrap("phone.sms_sent", map[string]any{"message_id": "m", "date_time": "2026-12-09T15:10:00Z"})
	if got := MapSMSEvents("phone.sms_sent", withTime)[0].Data["status_at"]; got != "2026-12-09T15:10:00Z" {
		t.Fatalf("sent status_at %v", got)
	}
	failed := map[string]any{"event": "phone.sms_sent_failed", "event_ts": int64(1765292400000), "payload": map[string]any{"object": map[string]any{"message_id": "m"}}}
	if got := MapSMSEvents("phone.sms_sent_failed", failed)[0].Data["status_at"]; got != "2025-12-09T15:00:00Z" {
		t.Fatalf("failed status_at from event_ts %v", got)
	}
	none := map[string]any{"event": "phone.sms_sent", "payload": map[string]any{"object": map[string]any{"message_id": "m"}}}
	if got, ok := MapSMSEvents("phone.sms_sent", none)[0].Data["status_at"]; !ok || got != "" {
		t.Fatalf("no Zoom time: %v %v", got, ok)
	}
	refused := wrap(SMSRefusedEvent, map[string]any{"provider_message_id": "refused-1", "error_code": "33114"})
	if got, ok := MapSMSEvents(SMSRefusedEvent, refused)[0].Data["status_at"]; !ok || got != "" {
		t.Fatalf("refusal status_at %v %v", got, ok)
	}
}

// The inbox keeps no attachment address: StripSMSAttachmentURLs takes download_url
// and file_url off every attachment of a texting webhook, keeps the attachment
// and every other field with numbers exact, and returns each inbound attachment's
// address under its media_ref for artifact_locations. A body with no address
// comes back unchanged, and SMSAttachmentRefs still finds the refs by id.
func TestStripSMSAttachmentURLs(t *testing.T) {
	raw := []byte(`{"event":"phone.sms_received","event_ts":1765292645123,"payload":{"account_id":"a","object":{"message_id":"m","message":"Hi",` +
		`"attachments":[{"id":"att-1","name":"photo.jpg","size":12,"type":"JPG","download_url":"https://zoom.us/v2/download/sms/att-1"},{"id":"att-2","file_url":"https://file.zoom.us/f/att-2?access_token=x"}]}}}`)
	out, locations, err := StripSMSAttachmentURLs("phone.sms_received", raw)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(out), "download_url") || strings.Contains(string(out), "file_url") || strings.Contains(string(out), "zoom.us") {
		t.Fatalf("addresses kept: %s", out)
	}
	if !strings.Contains(string(out), `"event_ts":1765292645123`) || !strings.Contains(string(out), `"id":"att-1"`) || !strings.Contains(string(out), `"name":"photo.jpg"`) || !strings.Contains(string(out), `"id":"att-2"`) {
		t.Fatalf("other fields changed: %s", out)
	}
	if len(locations) != 2 || locations[SMSAttachmentRefPrefix+"att-1"] != "https://zoom.us/v2/download/sms/att-1" || locations[SMSAttachmentRefPrefix+"att-2"] != "https://file.zoom.us/f/att-2?access_token=x" {
		t.Fatalf("locations %v", locations)
	}
	var full map[string]any
	if err := json.Unmarshal(out, &full); err != nil {
		t.Fatal(err)
	}
	if refs := SMSAttachmentRefs("phone.sms_received", full); strings.Join(refs, " ") != SMSAttachmentRefPrefix+"att-1 "+SMSAttachmentRefPrefix+"att-2" {
		t.Fatalf("refs %v", refs)
	}
	if len(SMSAttachmentURLs("phone.sms_received", full)) != 0 {
		t.Fatal("the stripped body still gives addresses")
	}

	sent := []byte(`{"event":"phone.sms_sent","payload":{"object":{"message_id":"m2","attachments":[{"id":"att-3","download_url":"https://zoom.us/v2/download/sms/att-3"}]}}}`)
	out, locations, err = StripSMSAttachmentURLs("phone.sms_sent", sent)
	if err != nil || strings.Contains(string(out), "download_url") || len(locations) != 0 {
		t.Fatalf("sent: %s %v %v", out, locations, err)
	}

	plain := []byte(`{"event":"phone.sms_received","payload":{"object":{"message_id":"m3","message":"No picture"}}}`)
	out, locations, err = StripSMSAttachmentURLs("phone.sms_received", plain)
	if err != nil || string(out) != string(plain) || len(locations) != 0 {
		t.Fatalf("plain: %s %v %v", out, locations, err)
	}
	if _, _, err := StripSMSAttachmentURLs("phone.sms_received", []byte(`not json`)); err == nil {
		t.Fatal("a body that isn't JSON was read")
	}
}
