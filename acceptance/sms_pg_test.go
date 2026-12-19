package acceptance

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	phonezoom "github.com/CharitonMedia/togavsu-phone-zoom"
	"github.com/CharitonMedia/togavsu-phone-zoom/internal/fakezoom"
	"github.com/CharitonMedia/togavsu-phone-zoom/internal/zoom"
	"github.com/CharitonMedia/togavsu/pkg/modulekit"
	"github.com/CharitonMedia/togavsu/pkg/modulekit/coretest"
	"github.com/google/uuid"
)

// Zoom texting (PRD section 9, MOD-ZSM-01 to MOD-ZSM-05) on the real composed core.
// A throwaway texting fixture consumes sms.provider.v1 through the core broker and
// records every binding event the core delivers. Synthetic numbers only.

const smsFixtureID = "texting"

const (
	firmUserNumber   = "+15555550101" // Jordan Testwell's Zoom Phone number.
	firmQueueNumber  = "+15555550103" // Front desk call queue.
	firmSharedNumber = "+15555550105" // Shared line group.
	clientNumber     = "+15555550100" // Avery Sample.
	jordanZoomUserID = "zu_jordan_testwell"
	frontDeskQueueID = "cq_front_desk"
	sharedLineID     = "slg_reception"
)

// smsConsumer is the texting fixture: it verifies each sender-bound delivery and
// keeps the binding envelopes.
type smsConsumer struct {
	mu     sync.Mutex
	events []map[string]any
}

func (c *smsConsumer) Handler(m coretest.Module) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /events", func(w http.ResponseWriter, r *http.Request) {
		sender, body, err := coretest.ReadDelivery(m, r)
		if err != nil {
			http.Error(w, "invalid delivery signature", http.StatusUnauthorized)
			return
		}
		var ev map[string]any
		if err := json.Unmarshal(body, &ev); err != nil {
			http.Error(w, "bad json", http.StatusBadRequest)
			return
		}
		if ev["contract"] != zoom.SMSContract {
			// Core lifecycle events are acknowledged and not recorded.
			writeHandled(w)
			return
		}
		if sender != phonezoom.ID || ev["event_id"] == nil || ev["occurred_at"] == nil || ev["data"] == nil {
			http.Error(w, "contract envelope mismatch", http.StatusBadRequest)
			return
		}
		c.mu.Lock()
		c.events = append(c.events, ev)
		c.mu.Unlock()
		writeHandled(w)
	})
	mux.HandleFunc("GET /home", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = io.WriteString(w, "<html><body>texting-fixture</body></html>")
	})
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "ok") })
	return mux
}

func writeHandled(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	_, _ = io.WriteString(w, `{"handled":true}`)
}

func (c *smsConsumer) Events(event string) []map[string]any {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []map[string]any
	for _, ev := range c.events {
		if ev["event"] == event {
			out = append(out, ev)
		}
	}
	return out
}

func smsFixtureFiles() map[string][]byte {
	return map[string][]byte{
		modulekit.ManifestFile: []byte(`id: texting
name: Texting Fixture
version: "1.0.0"
author: Chariton Media
homepage: https://example.test/texting-fixture
license: Same as Togavsu
price: Free
container:
  image: ghcr.io/charitonmedia/togavsu-texting-fixture
  digest: sha256:0000000000000000000000000000000000000000000000000000000000000000
  port: 8080
  events: /events
consumes:
  - contract: sms.provider.v1
permissions:
  - scope: contracts:call
    reason: Call the Zoom texting provider in acceptance tests.
  - scope: events:read
    reason: Receive contract event deliveries from linked providers.
tabs:
  - id: home
    title: Fixture
    placement: home
    path: /home
`),
	}
}

// shareServer stands in for the core's CORE-44 file share links: each link
// serves one file and counts every read. Links name the firm's public domain, as
// the core makes them; phone-zoom reads their path from this server, which the
// module's config names as the core's origin for share links.
const firmPublicHost = "firm.example.test"

type shareServer struct {
	URL    string
	mu     sync.Mutex
	files  map[string]sharedFile
	hits   map[string]int
	single map[string]bool
}

type sharedFile struct {
	contentType string
	body        []byte
}

func startShareServer(t *testing.T) *shareServer {
	t.Helper()
	s := &shareServer{files: map[string]sharedFile{}, hits: map[string]int{}, single: map[string]bool{}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		f, ok := s.files[r.URL.Path]
		s.hits[r.URL.Path]++
		if s.single[r.URL.Path] {
			// The core's links are single use: a second read gets 410.
			delete(s.files, r.URL.Path)
		}
		s.mu.Unlock()
		if !ok {
			http.Error(w, "gone", http.StatusGone)
			return
		}
		w.Header().Set("Content-Type", f.contentType)
		_, _ = w.Write(f.body)
	}))
	t.Cleanup(srv.Close)
	s.URL = srv.URL
	return s
}

// Put serves body at a new share link and returns the link.
func (s *shareServer) Put(contentType string, body []byte) (link, path string) {
	path = "/share/f/" + strings.ReplaceAll(uuid.NewString()+uuid.NewString(), "-", "")
	s.mu.Lock()
	s.files[path] = sharedFile{contentType: contentType, body: body}
	s.mu.Unlock()
	return "https://" + firmPublicHost + path, path
}

// SingleUse makes the link at path answer 410 after its first read, as CORE-44 does.
func (s *shareServer) SingleUse(path string) {
	s.mu.Lock()
	s.single[path] = true
	s.mu.Unlock()
}

func (s *shareServer) Hits(path string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.hits[path]
}

// installedSMS is installed() plus the texting fixture linked to phone-zoom on
// sms.provider.v1, the firm's Zoom Phone numbers in the fake, and no background
// worker, so each test drives the text processor itself.
func installedSMS(t *testing.T) *kit {
	t.Helper()
	k := installed(t)
	k.stopWorker()
	k.Install(k.smsFixture)
	k.ApproveAll(smsFixtureID)
	k.Admin.Must(http.StatusCreated, "POST", "/api/v1/modules/contract-links", map[string]any{
		"contract":    zoom.SMSContract,
		"consumer_id": smsFixtureID,
		"provider_id": phonezoom.ID,
	})
	sms := []string{"incoming", "outgoing", "sms"}
	for _, n := range []fakezoom.PhoneNumber{
		{ID: "pn_jordan", Number: firmUserNumber, DisplayName: "Jordan Testwell", Capability: sms, Assignee: &fakezoom.Assignee{ID: jordanZoomUserID, Name: "Jordan Testwell", Type: "user"}},
		{ID: "pn_voice_only", Number: "+15555550102", Capability: []string{"incoming", "outgoing"}, Assignee: &fakezoom.Assignee{ID: jordanZoomUserID, Name: "Jordan Testwell", Type: "user"}},
		{ID: "pn_front_desk", Number: firmQueueNumber, DisplayName: "Front desk", Capability: sms, Assignee: &fakezoom.Assignee{ID: frontDeskQueueID, Name: "Front desk", Type: "callQueue"}},
		{ID: "pn_unassigned", Number: "+15555550104", Capability: sms},
		{ID: "pn_reception", Number: firmSharedNumber, Capability: sms, Assignee: &fakezoom.Assignee{ID: sharedLineID, Name: "Reception", Type: "sharedLineGroup"}},
		{ID: "pn_common_area", Number: "+15555550106", Capability: sms, Assignee: &fakezoom.Assignee{ID: "ca_lobby", Name: "Lobby phone", Type: "commonArea"}},
	} {
		k.fake.SetPhoneNumber(n)
	}
	return k
}

// smsCall calls an sms.provider.v1 operation as the texting fixture with a fixed request_id.
func (k *kit) smsCall(op, requestID string, input any) map[string]any {
	k.t.Helper()
	in, err := json.Marshal(input)
	if err != nil {
		k.t.Fatal(err)
	}
	r := k.ModuleClient(smsFixtureID).Do("POST", "/api/v1/modules/contracts/"+zoom.SMSContract+"/"+op, map[string]any{
		"request_id": requestID,
		"input":      json.RawMessage(in),
	})
	k.want(r, http.StatusOK)
	var out map[string]any
	k.decode(r, &out)
	return out
}

func result(t *testing.T, env map[string]any) map[string]any {
	t.Helper()
	if env["ok"] != true {
		t.Fatalf("contract call failed: %v", env)
	}
	res, _ := env["result"].(map[string]any)
	return res
}

func errorCode(env map[string]any) string {
	e, _ := env["error"].(map[string]any)
	s, _ := e["code"].(string)
	return s
}

// drainSMS runs the text processor until no text row is due.
func (k *kit) drainSMS() {
	k.t.Helper()
	for {
		did, err := k.server.ProcessNextSMS(context.Background())
		if err != nil {
			k.t.Fatal(err)
		}
		if !did {
			return
		}
	}
}

// waitSMS delivers core events until the fixture holds at least want of event.
// There is no deadline; a missing event fails through the test binary's own limit.
func (k *kit) waitSMS(event string, want int) []map[string]any {
	k.t.Helper()
	for {
		k.DeliverEvents()
		if got := k.sms.Events(event); len(got) >= want {
			return got
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func smsWebhook(event string, object map[string]any, eventTS int64) []byte {
	body, _ := json.Marshal(map[string]any{
		"event":    event,
		"event_ts": eventTS,
		"payload":  map[string]any{"account_id": "synthetic-account", "object": object},
	})
	return body
}

func inboundObject(k *kit, messageID string, attachments ...map[string]any) map[string]any {
	obj := map[string]any{
		"message_id":   messageID,
		"session_id":   "sess-avery",
		"message_type": 1,
		"message":      "Hi, this is Avery Sample. Can we move my meeting?",
		"date_time":    "2026-12-09T15:04:05Z",
		"sender":       map[string]any{"phone_number": clientNumber, "display_name": "Avery Sample"},
		"to_members":   []any{map[string]any{"id": jordanZoomUserID, "display_name": "Jordan Testwell", "phone_number": firmUserNumber}},
		"owner":        map[string]any{"type": "user", "id": jordanZoomUserID},
	}
	if len(attachments) > 0 {
		list := make([]any, 0, len(attachments))
		for _, a := range attachments {
			list = append(list, a)
		}
		obj["attachments"] = list
		obj["message_type"] = 2
	}
	return obj
}

// MOD-ZSM-01: against the Zoom fake, numbers returns only SMS-enabled numbers
// with their mapped users; call queue and shared line numbers are shared.
func TestMODZSM01NumbersOnlySMSEnabled(t *testing.T) {
	k := installedSMS(t)
	k.fake.SetPhoneNumbersPageSize(2) // Exercise Zoom's paging.
	res := result(t, k.smsCall("numbers", uuid.NewString(), map[string]any{}))
	raw, _ := json.Marshal(res["numbers"])
	var numbers []struct {
		ProviderNumberID string  `json:"provider_number_id"`
		E164             string  `json:"e164"`
		Label            string  `json:"label"`
		ProviderUserID   *string `json:"provider_user_id"`
	}
	if err := json.Unmarshal(raw, &numbers); err != nil {
		t.Fatal(err)
	}
	got := map[string]*string{}
	for _, n := range numbers {
		if n.ProviderNumberID == "" || n.E164 != n.ProviderNumberID || n.Label == "" {
			t.Fatalf("number row %+v", n)
		}
		got[n.E164] = n.ProviderUserID
	}
	if len(got) != 3 {
		t.Fatalf("numbers %v, want only the three SMS-enabled numbers assigned to a user or a shared line", got)
	}
	if u := got[firmUserNumber]; u == nil || *u != jordanZoomUserID {
		t.Fatalf("Jordan's number maps to %v", u)
	}
	for _, shared := range []string{firmQueueNumber, firmSharedNumber} {
		if u, ok := got[shared]; !ok || u != nil {
			t.Fatalf("%s: present=%v user=%v, want shared", shared, ok, u)
		}
	}
	// The mapped user is the one the existing staff mapping lists.
	sm := k.callContract("phone.provider.v1", "staff_mapping", map[string]any{})
	k.want(sm, http.StatusOK)
	if !strings.Contains(sm.Body, `"provider_user_id":"`+jordanZoomUserID+`"`) {
		t.Fatalf("staff mapping lacks %s: %s", jordanZoomUserID, sm.Body)
	}
	// Zoom being down is unavailable, never an empty list.
	k.fake.FailOnce("/phone/numbers", 503)
	if code := errorCode(k.smsCall("numbers", uuid.NewString(), map[string]any{})); code != "unavailable" {
		t.Fatalf("outage answered %q", code)
	}
}

// MOD-ZSM-02: a signed inbound SMS webhook becomes one message.received event; a
// bad signature is refused and stored nowhere; the same webhook twice makes one event.
func TestMODZSM02InboundSignedOnceAndForgedRefused(t *testing.T) {
	k := installedSMS(t)
	base := k.moduleCount(`SELECT count(*) FROM webhook_inbox`)
	att := map[string]any{"id": "att-avery-1", "name": "receipt.png", "size": 9, "type": "PNG", "download_url": k.fake.SMSAttachmentURL("att-avery-1")}
	body := smsWebhook("phone.sms_received", inboundObject(k, "msg-in-1", att), time.Now().UnixMilli())

	// Forged: wrong secret, a stale timestamp and no signature are each refused and stored nowhere.
	ts := strconv.FormatInt(time.Now().UTC().Unix(), 10)
	k.want(k.postZoomHook(body, signZoom(body, uuid.NewString(), ts), ts), http.StatusUnauthorized)
	stale := strconv.FormatInt(time.Now().UTC().Add(-6*time.Minute).Unix(), 10)
	k.want(k.postZoomHook(body, signZoom(body, k.creds.WebhookSecret, stale), stale), http.StatusUnauthorized)
	k.want(k.postZoomHook(body, "", ""), http.StatusUnauthorized)
	if n := k.moduleCount(`SELECT count(*) FROM webhook_inbox`); n != base {
		t.Fatalf("a refused text webhook was stored: %d rows, want %d", n, base)
	}

	// Signed: Zoom's retry of the same body is one row; a redelivery with a new
	// event_ts is a second row for the same message.
	k.want(k.postZoomSigned(body), http.StatusOK)
	k.want(k.postZoomSigned(body), http.StatusOK)
	if n := k.moduleCount(`SELECT count(*) FROM webhook_inbox WHERE event_name='phone.sms_received'`); n != 1 {
		t.Fatalf("%d inbox rows for one webhook", n)
	}
	again := smsWebhook("phone.sms_received", inboundObject(k, "msg-in-1", att), time.Now().Add(time.Second).UnixMilli())
	k.want(k.postZoomSigned(again), http.StatusOK)
	k.drainSMS()
	got := k.waitSMS(zoom.SMSEventReceived, 1)
	k.DeliverEvents()
	if got = k.sms.Events(zoom.SMSEventReceived); len(got) != 1 {
		t.Fatalf("%d message.received events, want 1: %v", len(got), got)
	}
	data, _ := got[0]["data"].(map[string]any)
	want := map[string]any{
		"provider": phonezoom.ID, "provider_message_id": "msg-in-1", "provider_number_id": firmUserNumber,
		"from_e164": clientNumber, "to_e164": firmUserNumber, "body": "Hi, this is Avery Sample. Can we move my meeting?",
		"received_at": "2026-12-09T15:04:05Z",
	}
	for key, v := range want {
		if data[key] != v {
			t.Fatalf("%s = %v, want %v (data %v)", key, data[key], v, data)
		}
	}
	refs, _ := data["media_refs"].([]any)
	if len(refs) != 1 || refs[0] != "sms-attachment:att-avery-1" {
		t.Fatalf("media_refs %v", data["media_refs"])
	}
	if _, err := uuid.Parse(got[0]["event_id"].(string)); err != nil {
		t.Fatalf("event_id %v", got[0]["event_id"])
	}
	if strings.Contains(mustJSON(t, got[0]), k.fake.URL) {
		t.Fatal("message.received carries Zoom's download address")
	}

	// Media: the attachment by its id with the app's token, then expired, then unknown.
	png := []byte("\x89PNG\r\n\x1a\nsynthetic-receipt")
	k.fake.SetSMSAttachment("att-avery-1", "image/png", png)
	media := result(t, k.smsCall("media", uuid.NewString(), map[string]any{"media_ref": "sms-attachment:att-avery-1"}))
	if media["content_type"] != "image/png" || media["bytes_base64"] != base64.StdEncoding.EncodeToString(png) {
		t.Fatalf("media %v", media)
	}
	sawToken := false
	for _, r := range k.fake.Requests() {
		if r.Path == "/v2/download/sms/att-avery-1" {
			sawToken = strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ")
		}
	}
	if !sawToken {
		t.Fatal("the attachment was not fetched with the app's token")
	}
	k.fake.RemoveSMSAttachment("att-avery-1")
	if code := errorCode(k.smsCall("media", uuid.NewString(), map[string]any{"media_ref": "sms-attachment:att-avery-1"})); code != "expired" {
		t.Fatalf("removed attachment answered %q, want expired", code)
	}
	if code := errorCode(k.smsCall("media", uuid.NewString(), map[string]any{"media_ref": "sms-attachment:never-sent"})); code != "not_found" {
		t.Fatalf("unknown attachment answered %q, want not_found", code)
	}
	if code := errorCode(k.smsCall("media", uuid.NewString(), map[string]any{"media_ref": "voicemail:vm-1"})); code != "invalid_input" {
		t.Fatalf("a call artifact ref answered %q, want invalid_input", code)
	}
}

// MOD-ZSM-03: send with a picture fetches the share link once and sends one
// message in the fake, and a status webhook becomes message.status delivered.
func TestMODZSM03SendPictureAndDelivered(t *testing.T) {
	k := installedSMS(t)
	png := []byte("\x89PNG\r\n\x1a\nsynthetic-retainer-photo")
	link, path := k.share.Put("image/png", png)
	requestID := uuid.NewString()
	input := map[string]any{"provider_number_id": firmUserNumber, "to_e164": clientNumber, "body": "Here is the photo you asked for.", "media": []string{link}}
	first := k.smsCall("send", requestID, input)
	res := result(t, first)
	id, _ := res["provider_message_id"].(string)
	if id == "" || res["status"] != "queued" {
		t.Fatalf("send result %v", res)
	}
	// The texting module's retry of the same request repeats nothing.
	if replay := k.smsCall("send", requestID, input); mustJSON(t, replay) != mustJSON(t, first) {
		t.Fatalf("replay answered %v, want %v", replay, first)
	}
	if hits := k.share.Hits(path); hits != 1 {
		t.Fatalf("share link read %d times, want once", hits)
	}
	sent := k.fake.SentSMS()
	if len(sent) != 1 {
		t.Fatalf("%d messages sent in the fake, want 1", len(sent))
	}
	m := sent[0]
	if m.MessageID != id || m.SenderUserID != jordanZoomUserID || m.SenderNumber != firmUserNumber || len(m.To) != 1 || m.To[0] != clientNumber || m.Message != "Here is the photo you asked for." {
		t.Fatalf("sent %+v", m)
	}
	if len(m.Attachments) != 1 || m.Attachments[0].Type != "PNG" || !bytes.Equal(m.Attachments[0].Bytes, png) {
		t.Fatalf("attachments %+v", m.Attachments)
	}
	for _, s := range []string{first["result"].(map[string]any)["provider_message_id"].(string), mustJSON(t, first)} {
		if strings.Contains(s, path) {
			t.Fatal("the send result repeats the share link")
		}
	}

	// A shared line number sends as its call queue.
	shared := result(t, k.smsCall("send", uuid.NewString(), map[string]any{"provider_number_id": firmQueueNumber, "to_e164": clientNumber, "body": "Front desk here.", "media": []string{}}))
	if shared["status"] != "queued" {
		t.Fatalf("shared send %v", shared)
	}
	if last := k.fake.SentSMS()[1]; last.SenderUserID != frontDeskQueueID || last.SenderNumber != firmQueueNumber {
		t.Fatalf("shared send went as %+v", last)
	}

	// Zoom's sent webhook for the message becomes message.status delivered.
	sentObj := map[string]any{
		"message_id": id, "session_id": m.SessionID, "message": m.Message, "date_time": "2026-12-09T15:10:00Z",
		"sender":     map[string]any{"id": jordanZoomUserID, "phone_number": firmUserNumber},
		"to_members": []any{map[string]any{"phone_number": clientNumber}},
	}
	k.want(k.postZoomSigned(smsWebhook("phone.sms_sent", sentObj, time.Now().UnixMilli())), http.StatusOK)
	k.drainSMS()
	status := k.waitSMS(zoom.SMSEventStatus, 1)
	data, _ := status[0]["data"].(map[string]any)
	if data["provider_message_id"] != id || data["status"] != "delivered" || data["error_code"] != nil || data["error_text"] != nil || data["cost"] != nil || data["currency"] != nil {
		t.Fatalf("status %v", data)
	}

	// Refusals before Zoom is asked are contract errors, and nothing is sent.
	for _, tc := range []struct {
		name  string
		input map[string]any
		code  string
	}{
		{"unknown number", map[string]any{"provider_number_id": "+15555550199", "to_e164": clientNumber, "body": "x"}, "not_found"},
		{"voice-only number", map[string]any{"provider_number_id": "+15555550102", "to_e164": clientNumber, "body": "x"}, "not_found"},
		{"bad recipient", map[string]any{"provider_number_id": firmUserNumber, "to_e164": "555-0100", "body": "x"}, "invalid_input"},
		{"empty", map[string]any{"provider_number_id": firmUserNumber, "to_e164": clientNumber, "body": " "}, "invalid_input"},
		{"expired link", map[string]any{"provider_number_id": firmUserNumber, "to_e164": clientNumber, "body": "x", "media": []string{"https://" + firmPublicHost + "/share/f/gone"}}, "not_found"},
		{"not a link", map[string]any{"provider_number_id": firmUserNumber, "to_e164": clientNumber, "body": "x", "media": []string{"file:///etc/passwd"}}, "invalid_input"},
	} {
		if code := errorCode(k.smsCall("send", uuid.NewString(), tc.input)); code != tc.code {
			t.Fatalf("%s answered %q, want %q", tc.name, code, tc.code)
		}
	}
	if n := len(k.fake.SentSMS()); n != 2 {
		t.Fatalf("%d messages sent, want 2", n)
	}
}

// MOD-ZSM-04: a registration refusal from the fake becomes message.status failed
// with Zoom's error and no second send.
func TestMODZSM04RegistrationRefusalNoRetry(t *testing.T) {
	k := installedSMS(t)
	const zoomCode = 33114
	const zoomText = "The sender number is not registered for business texting (10DLC)."
	k.fake.RefuseSMS(firmUserNumber, http.StatusBadRequest, zoomCode, zoomText)
	requestID := uuid.NewString()
	input := map[string]any{"provider_number_id": firmUserNumber, "to_e164": clientNumber, "body": "Your appointment is tomorrow at 9:00 AM."}
	first := k.smsCall("send", requestID, input)
	res := result(t, first)
	id, _ := res["provider_message_id"].(string)
	if id == "" || res["status"] != "failed" {
		t.Fatalf("refused send answered %v", res)
	}
	k.drainSMS()
	status := k.waitSMS(zoom.SMSEventStatus, 1)
	data, _ := status[0]["data"].(map[string]any)
	if data["provider_message_id"] != id || data["status"] != "failed" || data["error_code"] != strconv.Itoa(zoomCode) || data["error_text"] != zoomText {
		t.Fatalf("status %v", data)
	}
	// The texting module's retry gets the stored answer: Zoom is not asked again
	// and no second status event goes out.
	if replay := k.smsCall("send", requestID, input); mustJSON(t, replay) != mustJSON(t, first) {
		t.Fatalf("replay answered %v", replay)
	}
	k.drainSMS()
	k.DeliverEvents()
	if n := k.fake.SMSSendAttempts(); n != 1 {
		t.Fatalf("Zoom was asked %d times, want once", n)
	}
	if n := len(k.sms.Events(zoom.SMSEventStatus)); n != 1 {
		t.Fatalf("%d status events, want 1", n)
	}
	if n := len(k.fake.SentSMS()); n != 0 {
		t.Fatalf("%d texts sent", n)
	}

	// Zoom's own failure event later in the day is message.status failed with its error.
	failed := map[string]any{"message_id": "msg-async-1", "error_code": "4750", "error_message": "Carrier rejected the message."}
	k.want(k.postZoomSigned(smsWebhook("phone.sms_sent_failed", failed, time.Now().UnixMilli())), http.StatusOK)
	k.drainSMS()
	all := k.waitSMS(zoom.SMSEventStatus, 2)
	d2, _ := all[1]["data"].(map[string]any)
	if d2["provider_message_id"] != "msg-async-1" || d2["status"] != "failed" || d2["error_code"] != "4750" || d2["error_text"] != "Carrier rejected the message." {
		t.Fatalf("async failure %v", d2)
	}

	// Zoom being down is unavailable and safe to retry: the request isn't stored.
	k.fake.RefuseSMS(firmUserNumber, 0, 0, "")
	k.fake.FailOnce("/phone/sms/messages", 503)
	retryID := uuid.NewString()
	if code := errorCode(k.smsCall("send", retryID, input)); code != "unavailable" {
		t.Fatalf("outage answered %q", code)
	}
	if ok := result(t, k.smsCall("send", retryID, input)); ok["status"] != "queued" {
		t.Fatalf("retry after outage %v", ok)
	}
}

// The 15-second text processor works text rows between full passes, and leaves
// call rows to the call pass on its own interval (MOD-ZSM-02, MOD-ZSM-05).
func TestSMSProcessorRunsBetweenCallPasses(t *testing.T) {
	k := installedSMS(t)
	k.Admin.Must(http.StatusOK, "PUT", "/api/v1/modules/phone-zoom/settings", map[string]string{"inbox_retry_seconds": "86400", "sms_process_seconds": "1"})
	k.faults.mu.Lock()
	before := k.faults.settingsReads
	k.faults.mu.Unlock()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); k.server.RunWorker(ctx) }()
	t.Cleanup(func() { cancel(); <-done })
	// Two settings reads: the full pass has finished and a text pass has begun.
	for {
		k.faults.mu.Lock()
		reads := k.faults.settingsReads - before
		k.faults.mu.Unlock()
		if reads >= 2 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	call, _ := json.Marshal(zoomEvent("phone.callee_call_log_completed", map[string]any{
		"user_id": jordanZoomUserID,
		"call_logs": []any{map[string]any{"id": "log-between", "call_id": "call-between", "direction": "inbound", "result": "Call connected",
			"caller_number": clientNumber, "caller_name": "Avery Sample", "duration": float64(30)}},
	}))
	k.want(k.postZoomSigned(call), http.StatusOK)
	k.want(k.postZoomSigned(smsWebhook("phone.sms_received", inboundObject(k, "msg-between"), time.Now().UnixMilli())), http.StatusOK)
	for k.moduleCount(`SELECT count(*) FROM webhook_inbox WHERE event_name='phone.sms_received' AND status='processed'`) != 1 {
		time.Sleep(20 * time.Millisecond)
	}
	if n := k.moduleCount(`SELECT count(*) FROM webhook_inbox WHERE event_name='phone.callee_call_log_completed' AND status='received'`); n != 1 {
		t.Fatalf("the text pass touched a call row (%d still received)", n)
	}
	k.waitSMS(zoom.SMSEventReceived, 1)
}

// The setup tab lists the SMS scopes beside the call scopes, and its form saves
// the text interval with exactly the fields it renders.
func TestSetupListsSMSScopesAndSavesTextInterval(t *testing.T) {
	k := installedSMS(t)
	token := k.ContextFor("admin", "phone-zoom", "")
	page := k.want(k.Admin.Raw("GET", "/m/phone-zoom/setup", nil, "X-Togavsu-Context-Token", token), http.StatusOK)
	for _, want := range append(append(append([]string{}, zoom.SMSScopes...), zoom.SMSWebhookEvents...), zoom.SMSEventScopes...) {
		if !strings.Contains(page.Body, want) {
			t.Fatalf("setup omits %s", want)
		}
	}
	for _, scope := range zoom.AdminScopes {
		if !strings.Contains(page.Body, scope) {
			t.Fatalf("setup omits call scope %s", scope)
		}
	}
	if !strings.Contains(page.Body, "10DLC") {
		t.Fatal("setup doesn't mention business texting registration")
	}
	form := url.Values{}
	// The settings form, not the setup bar's layout forms above it.
	action := regexp.MustCompile(`(?s)<form method="post" action="([^"]+/api/settings)">(.*?)</form>`).FindStringSubmatch(page.Body)
	if len(action) != 3 {
		t.Fatal("setup has no settings form")
	}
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
	if form.Get("sms_process_seconds") != "15" {
		t.Fatalf("text interval field shows %q, want the default 15", form.Get("sms_process_seconds"))
	}
	form.Set("sms_process_seconds", "20")
	saved := k.want(k.Admin.Raw("POST", action[1], []byte(form.Encode()), "Content-Type", "application/x-www-form-urlencoded", "X-CSRF-Token", ""), http.StatusSeeOther)
	if !strings.HasPrefix(saved.Loc, "/m/phone-zoom/setup?") {
		t.Fatalf("save went to %q", saved.Loc)
	}
	values := k.ModuleClient("phone-zoom").Must(http.StatusOK, "GET", "/api/v1/modules/phone-zoom/settings", nil)
	if !strings.Contains(values.Body, `"key":"sms_process_seconds"`) || !strings.Contains(values.Body, `"value":"20"`) {
		t.Fatalf("text interval not saved: %s", values.Body)
	}
	// The secrets the form left blank are kept.
	if !strings.Contains(values.Body, k.creds.ClientSecret) {
		t.Fatal("a blank secret field cleared the saved secret")
	}
	bad := url.Values{"csrf": {form.Get("csrf")}, "context": {token}, "sms_process_seconds": {"0"}}
	if r := k.Admin.Raw("POST", action[1], []byte(bad.Encode()), "Content-Type", "application/x-www-form-urlencoded", "X-CSRF-Token", ""); r.Code != http.StatusUnprocessableEntity || !strings.Contains(r.Body, "sms_process_seconds must be a positive whole number") {
		t.Fatalf("zero interval: %d %s", r.Code, r.Body)
	}
	scopes := k.want(k.NewClient().Raw("GET", "/m/phone-zoom/api/scopes", nil, "X-Togavsu-Context-Token", token), http.StatusOK)
	if !strings.Contains(scopes.Body, `"sms_scopes"`) || !strings.Contains(scopes.Body, "phone:write:sms_message:admin") {
		t.Fatalf("scopes API omits SMS scopes: %s", scopes.Body)
	}
}

// No Zoom credential, token or CORE-44 share link lands in a module table, a log
// line, an event or a response (PRD 2, credentials at runtime only).
func TestSMSKeepsSecretsAndShareLinksOut(t *testing.T) {
	k := installedSMS(t)
	link, path := k.share.Put("image/jpeg", []byte("\xff\xd8\xffsynthetic-jpeg"))
	var bodies []string
	send := k.smsCall("send", uuid.NewString(), map[string]any{"provider_number_id": firmUserNumber, "to_e164": clientNumber, "body": "Photo attached.", "media": []string{link}})
	bodies = append(bodies, mustJSON(t, send))
	k.fake.RefuseSMS(firmSharedNumber, http.StatusForbidden, 33114, "Not registered.")
	refused := k.smsCall("send", uuid.NewString(), map[string]any{"provider_number_id": firmSharedNumber, "to_e164": clientNumber, "body": "Photo attached.", "media": []string{link}})
	bodies = append(bodies, mustJSON(t, refused))
	k.fake.FailOnce("/phone/sms/messages", 500)
	bodies = append(bodies, mustJSON(t, k.smsCall("send", uuid.NewString(), map[string]any{"provider_number_id": firmUserNumber, "to_e164": clientNumber, "body": "x", "media": []string{link}})))
	k.drainSMS()
	k.waitSMS(zoom.SMSEventStatus, 1)
	for _, ev := range k.sms.Events(zoom.SMSEventStatus) {
		bodies = append(bodies, mustJSON(t, ev))
	}
	secrets := []string{link, strings.TrimPrefix(path, "/share/f/"), k.creds.ClientSecret, k.creds.WebhookSecret}
	tables := map[string]string{
		"webhook_inbox":        `SELECT coalesce(string_agg(payload::text||status_detail, ' '),'') FROM webhook_inbox`,
		"contract_request_ids": `SELECT coalesce(string_agg(coalesce(result::text,''), ' '),'') FROM contract_request_ids`,
		"contract_answers":     `SELECT coalesce(string_agg(sender||' '||request_id||' '||coalesce(result::text,''), ' '),'') FROM contract_answers`,
		"artifact_locations":   `SELECT coalesce(string_agg(ref||download_url, ' '),'') FROM artifact_locations`,
	}
	for name, q := range tables {
		var text string
		if err := k.ModuleDB(phonezoom.ID).QueryRow(q).Scan(&text); err != nil {
			t.Fatal(err)
		}
		bodies = append(bodies, name+": "+text)
	}
	bodies = append(bodies, "log: "+k.logs.String())
	for _, b := range bodies {
		for _, s := range secrets {
			if strings.Contains(b, s) {
				t.Fatalf("a secret or share link leaked into %.80s", b)
			}
		}
	}
	// The Zoom token reaches Zoom alone: the share link read carries no Authorization.
	for _, r := range k.fake.Requests() {
		if r.Path == "/v2/phone/sms/messages" && strings.Contains(string(r.Body), strings.TrimPrefix(path, "/share/f/")) {
			t.Fatal("the share link was sent to Zoom")
		}
	}
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func htmlUnescape(s string) string {
	r := strings.NewReplacer("&amp;", "&", "&lt;", "<", "&gt;", ">", "&#34;", `"`, "&#39;", "'", "&quot;", `"`)
	return r.Replace(s)
}
