package acceptance

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"html"
	"net/http"
	"net/url"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/CharitonMedia/togavsu-phone-zoom/internal/fakezoom"
	"github.com/CharitonMedia/togavsu-phone-zoom/internal/zoom"
	"github.com/google/uuid"
)

func TestPlaceCallInvalidNumberAndInvalidArtifact(t *testing.T) {
	k := installed(t)
	for _, tc := range []struct {
		op    string
		input map[string]any
		code  string
	}{
		{"place_call", map[string]any{"provider_user_id": "zu_jordan_testwell", "to_e164": "5555550100"}, "invalid_input"},
		{"softphone", map[string]any{}, "unsupported"},
		{"artifact", map[string]any{"ref": "https://evil.example/x"}, "invalid_input"},
	} {
		r := k.want(k.callContract("phone.provider.v1", tc.op, tc.input), http.StatusOK)
		assertError(t, r.Body, tc.code)
	}
}

func TestCreateMeetingConcurrentReplay(t *testing.T) {
	k := installed(t)
	k.fake.SetMeeting("zu_jordan_testwell", "https://example-law.test/j/81234567890", "81234567890")
	body := map[string]any{"request_id": uuid.NewString(), "input": map[string]any{
		"calendar_event_id": uuid.NewString(), "topic": "Sample v. Placeholder", "start": "2026-11-19T15:00:00Z", "duration_minutes": 30, "host_provider_user_id": "zu_jordan_testwell",
	}}
	var wg sync.WaitGroup
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r := k.ModuleClient(fixtureID).Do("POST", "/api/v1/modules/contracts/meetings.provider.v1/create_meeting_link", body)
			if r.Code != http.StatusOK {
				t.Errorf("status %d", r.Code)
				return
			}
			var out struct {
				OK     bool
				Result map[string]string
			}
			if err := json.Unmarshal([]byte(r.Body), &out); err != nil || !out.OK || out.Result["provider_meeting_id"] != "81234567890" {
				t.Errorf("incorrect meeting result")
			}
		}()
	}
	wg.Wait()
	n := 0
	for _, r := range k.fake.Requests() {
		if r.Method == "POST" && r.Path == "/v2/users/zu_jordan_testwell/meetings" {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("created %d meetings, want 1", n)
	}
}

func assertError(t *testing.T, body, code string) {
	t.Helper()
	var out struct {
		OK    bool
		Error struct{ Code string }
	}
	if err := json.Unmarshal([]byte(body), &out); err != nil || out.OK || out.Error.Code != code {
		t.Fatalf("want contract error %s; got %s", code, body)
	}
}

func TestCRCValidationRequiresFreshSignature(t *testing.T) {
	k := installed(t)
	k.stopWorker()
	body := []byte(`{"event":"endpoint.url_validation","payload":{"plainToken":"sample-token"}}`)
	ts := strconv.FormatInt(time.Now().Unix(), 10)
	stale := strconv.FormatInt(time.Now().Add(-6*time.Minute).Unix(), 10)
	future := strconv.FormatInt(time.Now().Add(6*time.Minute).Unix(), 10)
	baseline := k.moduleCount(`SELECT count(*) FROM webhook_inbox WHERE status='dismissed'`)
	zoomCalls := len(k.fake.Requests())
	for i, tc := range []struct {
		name string
		body []byte
		sig  string
		ts   string
	}{
		{name: "unsigned", body: body},
		{name: "missing_signature", body: body, ts: ts},
		{name: "missing_timestamp", body: body, sig: signZoom(body, k.creds.WebhookSecret, ts)},
		{name: "wrong_secret", body: body, sig: signZoom(body, uuid.NewString(), ts), ts: ts},
		{name: "changed_body", body: append(append([]byte(nil), body...), ' '), sig: signZoom(body, k.creds.WebhookSecret, ts), ts: ts},
		{name: "stale", body: body, sig: signZoom(body, k.creds.WebhookSecret, stale), ts: stale},
		{name: "future", body: body, sig: signZoom(body, k.creds.WebhookSecret, future), ts: future},
		{name: "invalid_timestamp", body: body, sig: signZoom(body, k.creds.WebhookSecret, "invalid"), ts: "invalid"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := k.postZoomHook(tc.body, tc.sig, tc.ts)
			if r.Code != http.StatusUnauthorized || strings.Contains(r.Body, "encryptedToken") {
				t.Fatalf("unauthenticated CRC returned %d: %s", r.Code, r.Body)
			}
			if k.moduleCount(`SELECT count(*) FROM webhook_inbox WHERE NOT signature_ok AND status='dismissed'`) != baseline+i+1 {
				t.Fatal("invalid validation request was not stored dismissed")
			}
		})
	}
	k.want(k.postZoomSigned(body), http.StatusOK)
	if k.moduleCount(`SELECT count(*) FROM webhook_inbox WHERE signature_ok`) != 0 {
		t.Fatal("CRC request entered the event queue")
	}
	if did, err := k.server.ProcessNextInbox(context.Background()); err != nil || did {
		t.Fatalf("dismissed validation request processed: did=%v err=%v", did, err)
	}
	k.DeliverEvents()
	if k.cons.Count() != 0 || len(k.fake.Requests()) != zoomCalls {
		t.Fatal("validation requests caused a provider call or contract event")
	}
}

func TestCRCReplyCannotBeReplayedAsEventSignature(t *testing.T) {
	k := installed(t)
	k.stopWorker()
	ts := strconv.FormatInt(time.Now().Unix(), 10)
	eventBody, _ := json.Marshal(zoomEvent("meeting.started", meetingObject()))
	for _, plain := range []string{"v0:" + ts + ":" + string(eventBody), "sample:token", "sample token", "sample/token", "sample+token", "sample=token", "é", ""} {
		crcBody, _ := json.Marshal(map[string]any{"event": "endpoint.url_validation", "payload": map[string]string{"plainToken": plain}})
		r := k.want(k.postZoomSigned(crcBody), http.StatusBadRequest)
		if strings.Contains(r.Body, "encryptedToken") {
			t.Fatal("invalid challenge returned an HMAC")
		}
	}
	// Replay a real, authenticated CRC response as the event's signature.
	crcBody := []byte(`{"event":"endpoint.url_validation","payload":{"plainToken":"Sample_0123456789-token"}}`)
	r := k.want(k.postZoomSigned(crcBody), http.StatusOK)
	var crc struct {
		Encrypted string `json:"encryptedToken"`
	}
	k.decode(r, &crc)
	if crc.Encrypted == "" {
		t.Fatal("valid challenge returned no HMAC")
	}
	if ok, reason := zoom.VerifySignature(k.creds.WebhookSecret, eventBody, "v0="+crc.Encrypted, ts, time.Now()); ok || reason != "signature mismatch" {
		t.Fatalf("CRC reply verified as event: ok=%v reason=%q", ok, reason)
	}
	k.want(k.postZoomHook(eventBody, "v0="+crc.Encrypted, ts), http.StatusOK)
	if k.moduleCount(`SELECT count(*) FROM webhook_inbox WHERE NOT signature_ok AND status='dismissed' AND status_detail='signature mismatch'`) != 1 {
		t.Fatal("event with CRC signature was not dismissed")
	}
	if did, err := k.server.ProcessNextInbox(context.Background()); err != nil || did {
		t.Fatalf("forged event processed: did=%v err=%v", did, err)
	}
	k.DeliverEvents()
	if k.cons.Count() != 0 {
		t.Fatal("forged event reached the phone consumer")
	}
}

func TestInboxDurabilityRetryAndDuplicate(t *testing.T) {
	k := installed(t)
	k.stopWorker()
	k.faults.mu.Lock()
	k.faults.failPushes = 1
	k.faults.mu.Unlock()
	body, _ := json.Marshal(zoomEvent("phone.recording_completed", map[string]any{"call_id": "call-sample", "recordings": []any{
		map[string]any{"id": "rec-1", "download_url": k.fake.URL + "/v2/download/recording/rec-1"},
		map[string]any{"id": "rec-2", "download_url": k.fake.URL + "/v2/download/recording/rec-2"},
	}}))
	k.want(k.postZoomSigned(body), 200)
	k.want(k.postZoomSigned(body), 200)
	if n := k.moduleCount(`SELECT count(*) FROM webhook_inbox`); n != 1 {
		t.Fatalf("%d rows for duplicate body", n)
	}
	if n := k.cons.Count(); n != 0 {
		t.Fatal("webhook processed inline")
	}
	if did, err := k.server.ProcessNextInbox(context.Background()); err != nil || !did {
		t.Fatalf("process: %v", err)
	}
	if k.moduleCount(`SELECT count(*) FROM webhook_inbox WHERE status='failed' AND processed_at IS NULL AND retry_count=1`) != 1 {
		t.Fatal("failure not durably scheduled")
	}
	if _, err := k.ModuleDB("phone-zoom").Exec(`UPDATE webhook_inbox SET next_attempt_at=now()`); err != nil {
		t.Fatal(err)
	}
	if did, err := k.server.ProcessNextInbox(context.Background()); err != nil || !did {
		t.Fatalf("retry: %v", err)
	}
	k.deliverAndWait(t, 2)
	if k.cons.Count() != 2 || k.moduleCount(`SELECT count(*) FROM webhook_inbox WHERE status='processed' AND delivered_count=2`) != 1 {
		t.Fatal("retry duplicated or lost events")
	}
	for _, e := range k.cons.Events() {
		data := e["data"].(map[string]any)
		if strings.HasPrefix(data["audio_ref"].(string), "http") {
			t.Fatal("URL leaked")
		}
	}
	if k.moduleCount(`SELECT count(*) FROM artifact_locations`) != 2 {
		t.Fatal("download locations not stored")
	}
	// A completed row is never claimed again.
	if did, err := k.server.ProcessNextInbox(context.Background()); err != nil || did {
		t.Fatalf("processed row reclaimed: %v", err)
	}
}

func TestWebhookDismissedBodyCanBeVerifiedLater(t *testing.T) {
	k := installed(t)
	k.stopWorker()
	k.Admin.Must(200, "PUT", "/api/v1/modules/phone-zoom/settings", map[string]string{"zoom_webhook_secret": ""})
	body, _ := json.Marshal(zoomEvent("phone.voicemail_received", map[string]any{"id": "vm-empty", "call_id": "call-sample"}))
	ts := strconv.FormatInt(time.Now().Unix(), 10)
	k.want(k.postZoomHook(body, signZoom(body, "", ts), ts), 200)
	if k.moduleCount(`SELECT count(*) FROM webhook_inbox WHERE status='dismissed' AND status_detail='webhook secret not set'`) != 1 {
		t.Fatal("empty secret accepted")
	}
	if did, err := k.server.ProcessNextInbox(context.Background()); err != nil || did {
		t.Fatalf("dismissed row processed: %v", err)
	}
	k.want(k.postZoomHook([]byte(`{"event":"endpoint.url_validation","payload":{"plainToken":"sample"}}`), "", ""), 503)
	k.faults.mu.Lock()
	k.faults.failSettings = true
	k.faults.mu.Unlock()
	k.want(k.postZoomSigned(body), 503)
	if k.moduleCount(`SELECT count(*) FROM webhook_inbox`) != 1 {
		t.Fatal("settings failure stored an event")
	}
	k.faults.mu.Lock()
	k.faults.failSettings = false
	k.faults.mu.Unlock()
	k.putZoomSettings()
	k.fake.SetVoicemail("vm-empty", 2, "Avery Sample message", "")
	k.want(k.postZoomSigned(body), 200)
	k.want(k.postZoomSigned(body), 200)
	if did, err := k.server.ProcessNextInbox(context.Background()); err != nil || !did {
		t.Fatalf("verified delivery not processed: %v", err)
	}
	if did, err := k.server.ProcessNextInbox(context.Background()); err != nil || did {
		t.Fatalf("duplicate delivery processed: %v", err)
	}
	k.deliverAndWait(t, 1)
	if k.cons.Count() != 1 || k.moduleCount(`SELECT count(*) FROM webhook_inbox WHERE signature_ok AND status='processed'`) != 1 || k.moduleCount(`SELECT count(*) FROM webhook_inbox WHERE NOT signature_ok AND status='dismissed'`) != 1 {
		t.Fatal("dismissed body blocked or duplicated the verified event")
	}
}

func TestWebhookInsertFailureIsNotAcknowledged(t *testing.T) {
	k := installed(t)
	k.stopWorker()
	db := k.ModuleDB("phone-zoom")
	if _, err := db.Exec(`ALTER TABLE webhook_inbox RENAME TO unavailable_inbox`); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := db.Exec(`ALTER TABLE unavailable_inbox RENAME TO webhook_inbox`); err != nil {
			t.Error(err)
		}
	})
	body, _ := json.Marshal(zoomEvent("phone.voicemail_received", map[string]any{"id": "vm-storage", "call_id": "call-storage"}))
	k.want(k.postZoomSigned(body), 500)
}

func TestPaginatedBackfillRetriesWithoutLoss(t *testing.T) {
	k := installed(t)
	k.stopWorker()
	k.fake.SetCallHistoryPageSize(1)
	for _, id := range []string{"call-1", "call-2"} {
		k.fake.AddCallHistory(fakezoom.CallHistoryEntry{ID: "log-" + id, CallID: id, Direction: "inbound", CallResult: "Call connected", CallerName: "Avery Sample", StartTime: "2026-11-19T14:00:00Z", EndTime: "2026-11-19T14:01:00Z", Duration: 60, CalleeUserID: "zu_jordan_testwell"})
	}
	r := k.want(k.callContract("phone.provider.v1", "backfill", map[string]string{"from": "2026-11-19T00:00:00Z", "to": "2026-11-20T00:00:00Z"}), 200)
	var out struct {
		OK     bool
		Result struct{ Queued int }
	}
	k.decode(r, &out)
	if !out.OK || out.Result.Queued != 2 || k.cons.Count() != 0 {
		t.Fatal("backfill did not queue both pages")
	}
	k.faults.mu.Lock()
	k.faults.failPushes = 1
	k.faults.mu.Unlock()
	for i := 0; i < 2; i++ {
		if _, err := k.server.ProcessNextInbox(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := k.ModuleDB("phone-zoom").Exec(`UPDATE webhook_inbox SET next_attempt_at=now() WHERE status='failed'`); err != nil {
		t.Fatal(err)
	}
	if _, err := k.server.ProcessNextInbox(context.Background()); err != nil {
		t.Fatal(err)
	}
	k.deliverAndWait(t, 2)
	if k.cons.Count() != 2 || k.moduleCount(`SELECT count(*) FROM webhook_inbox WHERE status='processed'`) != 2 {
		t.Fatal("backfill dropped or duplicated events")
	}
	for _, e := range k.cons.Events() {
		data := e["data"].(map[string]any)
		if data["backfilled"] != true || data["ended_at"] != "2026-11-19T14:01:00Z" || data["started_at"] != "2026-11-19T14:00:00Z" ||
			data["result"] != "connected" || data["external_number_raw"] != "+15555550100" || data["external_name"] != "Avery Sample" ||
			data["provider_user_id"] != "zu_jordan_testwell" || data["duration_seconds"] != float64(60) {
			t.Fatalf("incorrect backfill event: %v", data)
		}
	}
	pages := 0
	for _, r := range k.fake.Requests() {
		if r.Path == "/v2/phone/call_history" {
			pages++
			if r.Query.Get("page_size") == "" {
				t.Fatal("no page size")
			}
		}
	}
	if pages != 2 {
		t.Fatalf("%d pages", pages)
	}
}

// Backfill over a range longer than Zoom's one-month call_history window asks in
// date windows, keeps only calls inside the exact range, and maps the live
// call_history field names (outbound uses the callee number and caller user).
func TestBackfillLongRangeUsesDateWindowsAndLiveFields(t *testing.T) {
	k := installed(t)
	k.stopWorker()
	k.fake.AddCallHistory(fakezoom.CallHistoryEntry{ID: "log-out", CallID: "call-out", Direction: "outbound", CallResult: "No Answer", CallerDIDNumber: "+15555550101", CalleeDIDNumber: "+15555550100", CalleeName: "Riley Placeholder", CallerUserID: "zu_jordan_testwell", StartTime: "2026-08-15T15:00:00Z", EndTime: "2026-08-15T15:00:30Z", Duration: 30})
	k.fake.AddCallHistory(fakezoom.CallHistoryEntry{ID: "log-in", CallID: "call-in", Direction: "inbound", CallResult: "Call connected", CalleeUserID: "zu_jordan_testwell", StartTime: "2026-10-20T15:00:00Z", Duration: 90})
	k.fake.AddCallHistory(fakezoom.CallHistoryEntry{ID: "log-early", CallID: "call-early", Direction: "inbound", CallResult: "Call connected", StartTime: "2026-07-31T23:00:00Z"})
	k.fake.AddCallHistory(fakezoom.CallHistoryEntry{ID: "log-nocallid", Direction: "inbound", StartTime: "2026-09-01T15:00:00Z"})
	r := k.want(k.callContract("phone.provider.v1", "backfill", map[string]string{"from": "2026-08-01T00:00:00Z", "to": "2026-10-31T23:59:59Z"}), 200)
	var out struct {
		OK     bool
		Error  map[string]any
		Result struct{ Queued int }
	}
	k.decode(r, &out)
	if !out.OK || out.Result.Queued != 2 {
		t.Fatalf("backfill = %+v, want two queued", out)
	}
	windows := 0
	for _, req := range k.fake.Requests() {
		if req.Path != "/v2/phone/call_history" {
			continue
		}
		windows++
		from, err1 := time.Parse(time.DateOnly, req.Query.Get("from"))
		to, err2 := time.Parse(time.DateOnly, req.Query.Get("to"))
		if err1 != nil || err2 != nil || to.Sub(from) > 31*24*time.Hour {
			t.Fatalf("call_history window %v", req.Query)
		}
	}
	if windows < 3 {
		t.Fatalf("%d call_history windows for three months", windows)
	}
	for {
		did, err := k.server.ProcessNextInbox(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if !did {
			break
		}
	}
	k.deliverAndWait(t, 2)
	byID := map[string]map[string]any{}
	for _, e := range k.cons.Events() {
		data := e["data"].(map[string]any)
		byID[fmt.Sprint(data["provider_call_id"])] = data
	}
	o := byID["call-out"]
	if o == nil || o["direction"] != "outbound" || o["result"] != "no_answer" || o["external_number_raw"] != "+15555550100" ||
		o["external_name"] != "Riley Placeholder" || o["provider_user_id"] != "zu_jordan_testwell" || o["provider_call_log_id"] != "log-out" {
		t.Fatalf("outbound backfill event %v", o)
	}
	if byID["call-in"] == nil || byID["call-early"] != nil || len(byID) != 2 {
		t.Fatalf("backfill events %v", byID)
	}
}

func TestPendingVoicemailFetchedAgain(t *testing.T) {
	k := installed(t)
	k.stopWorker()
	k.fake.SetVoicemail("vm-poll", 17, "", "")
	body, _ := json.Marshal(zoomEvent("phone.voicemail_received", map[string]any{"id": "vm-poll", "call_id": "call-poll", "call_log_id": "log-poll", "callee_user_id": "zu_jordan_testwell", "caller_number": "+15555550100", "caller_name": "Avery Sample", "date_time": "2026-11-19T14:00:00Z", "duration": 12}))
	k.want(k.postZoomSigned(body), 200)
	if _, err := k.server.ProcessNextInbox(context.Background()); err != nil {
		t.Fatal(err)
	}
	k.deliverAndWait(t, 1)
	due := func() {
		t.Helper()
		if _, err := k.ModuleDB("phone-zoom").Exec(`UPDATE pending_transcripts SET next_check_at=now()`); err != nil {
			t.Fatal(err)
		}
	}
	due()
	if did, err := k.server.CheckNextTranscript(context.Background()); err != nil || !did {
		t.Fatalf("poll: %v", err)
	}
	if k.moduleCount(`SELECT count(*) FROM pending_transcripts WHERE retry_count=1`) != 1 {
		t.Fatal("unknown status was not pending")
	}
	k.fake.SetVoicemail("vm-poll", 2, "Avery Sample left a message about Sample v. Placeholder.", "")
	due()
	if _, err := k.server.CheckNextTranscript(context.Background()); err != nil {
		t.Fatal(err)
	}
	k.deliverAndWait(t, 2)
	events := k.cons.Events()
	if reflect.DeepEqual(events[0]["event_id"], events[1]["event_id"]) {
		t.Fatal("ready notification did not create a new event")
	}
	if !reflect.DeepEqual(events[0]["data"], events[1]["data"]) {
		t.Fatal("voicemail provider ids changed")
	}
	assertTranscript(t, k.callContract("phone.provider.v1", "transcript", map[string]string{"ref": "voicemail:vm-poll"}).Body, true, "")
	if k.moduleCount(`SELECT count(*) FROM pending_transcripts`) != 0 {
		t.Fatal("ready row remains pending")
	}
}

func TestArtifactsTranscriptsSummaryAndOutages(t *testing.T) {
	k := installed(t)
	k.stopWorker()
	audio := bytes.Repeat([]byte{0, 255, 34}, 1024*1024)
	k.fake.SetVoicemail("vm-audio", 999, "", "")
	k.fake.SetAudio("voicemail", "vm-audio", audio)
	for _, contract := range []string{"phone.provider.v1", "meetings.provider.v1"} {
		r := k.want(k.callContract(contract, "artifact", map[string]string{"ref": "voicemail:vm-audio"}), 200)
		var out struct {
			OK     bool
			Result struct {
				ContentType string `json:"content_type"`
				Bytes       string `json:"bytes_base64"`
			}
		}
		k.decode(r, &out)
		got, err := base64.StdEncoding.DecodeString(out.Result.Bytes)
		if err != nil || !out.OK || !bytes.Equal(got, audio) || out.Result.ContentType != "audio/wav" {
			t.Fatal("artifact changed or truncated")
		}
	}
	k.Admin.Must(200, "PATCH", "/api/v1/settings/modules.contract_call_max_bytes", map[string]any{"value": 1024})
	assertError(t, k.callContract("phone.provider.v1", "artifact", map[string]string{"ref": "voicemail:vm-audio"}).Body, "too_large")
	k.Admin.Must(200, "PATCH", "/api/v1/settings/modules.contract_call_max_bytes", map[string]any{"value": 8 << 20})
	assertError(t, k.callContract("phone.provider.v1", "artifact", map[string]string{"ref": "voicemail:missing"}).Body, "expired")
	assertError(t, k.callContract("meetings.provider.v1", "artifact", map[string]string{"ref": "mtg-rec:missing:audio"}).Body, "expired")
	uuid := "aB3/cd+EF=="
	k.fake.SetAudio("meeting", "audio", []byte("Sample meeting audio"))
	k.fake.SetAudio("meeting", "transcript", []byte("WEBVTT\n\nAvery Sample transcript"))
	k.fake.SetMeetingRecordings(uuid, []fakezoom.MeetingRecordingFile{{ID: "audio", FileType: "AUDIO", DownloadURL: k.fake.URL + "/v2/download/meeting/audio"}, {ID: "tx", FileType: "TRANSCRIPT", DownloadURL: k.fake.URL + "/v2/download/meeting/transcript"}})
	r := k.callContract("meetings.provider.v1", "artifact", map[string]string{"ref": "mtg-rec:" + uuid + ":audio"})
	var art struct{ OK bool }
	k.decode(r, &art)
	if !art.OK {
		t.Fatal("meeting artifact failed")
	}
	assertTranscript(t, k.callContract("meetings.provider.v1", "transcript", map[string]string{"ref": "meeting-transcript:" + uuid}).Body, true, "")
	k.fake.SetMeetingSummary(fakezoom.MeetingSummary{MeetingUUID: uuid, SummaryContent: "Sample v. Placeholder meeting summary"})
	r = k.callContract("meetings.provider.v1", "summary", map[string]string{"ref": "meeting-summary:" + uuid})
	var sum struct {
		OK     bool
		Result struct{ Text string }
	}
	k.decode(r, &sum)
	if !sum.OK || sum.Result.Text != "Sample v. Placeholder meeting summary" {
		t.Fatal("summary failed")
	}
	k.fake.SetMeetingRecordings("no-transcript", nil)
	assertTranscript(t, k.callContract("meetings.provider.v1", "transcript", map[string]string{"ref": "meeting-transcript:no-transcript"}).Body, false, "no transcript recording file")
	for _, tc := range []struct{ contract, op, ref, path string }{
		{"phone.provider.v1", "transcript", "recording:rec-outage", "/phone/recording_transcript/download/rec-outage"},
		{"meetings.provider.v1", "transcript", "meeting-transcript:" + uuid, "/meetings/" + fakezoom.EncodeURIComponent(uuid) + "/recordings"},
		{"meetings.provider.v1", "summary", "meeting-summary:" + uuid, "/meetings/" + fakezoom.EncodeURIComponent(uuid) + "/meeting_summary"},
	} {
		for _, status := range []int{500, 401} {
			k.fake.Fail(tc.path, status)
			assertError(t, k.callContract(tc.contract, tc.op, map[string]string{"ref": tc.ref}).Body, "unavailable")
			k.fake.Fail(tc.path, 0)
		}
	}
	if k.moduleCount(`SELECT (SELECT count(*) FROM contract_answers)+(SELECT count(*) FROM contract_request_ids)`) != 0 {
		t.Fatal("fetch results retained")
	}
}

// Transcripts and summaries follow Unified: what Zoom doesn't have is a result,
// not an error, and an AI Companion summary reads overview, labeled sections,
// then next steps.
func TestTranscriptsNotAvailableAndSummaryComposition(t *testing.T) {
	k := installed(t)
	k.stopWorker()
	// No cloud recording at all: Zoom answers 404 (code 3301).
	assertTranscript(t, k.want(k.callContract("meetings.provider.v1", "transcript", map[string]string{"ref": "meeting-transcript:never/recorded+=="}), 200).Body, false, "no transcript recording file")
	// A phone recording transcript Zoom doesn't have yet stays pending for Doc Tender.
	assertTranscript(t, k.want(k.callContract("phone.provider.v1", "transcript", map[string]string{"ref": "recording:rec-not-yet"}), 200).Body, false, "pending")
	// A blank transcript download is not available.
	k.fake.SetRecordingTranscript("rec-blank", "  \n")
	assertTranscript(t, k.want(k.callContract("phone.provider.v1", "transcript", map[string]string{"ref": "recording:rec-blank"}), 200).Body, false, "pending")
	// A voicemail marked ready with no words records no transcript.
	k.fake.SetVoicemail("vm-blank", 2, "", "")
	assertTranscript(t, k.want(k.callContract("phone.provider.v1", "transcript", map[string]string{"ref": "voicemail:vm-blank"}), 200).Body, false, "none")

	uuid := "Zx9/Qr+St=="
	k.fake.SetMeetingSummary(fakezoom.MeetingSummary{
		MeetingUUID:     uuid,
		SummaryOverview: "Jordan Testwell met Avery Sample about Sample v. Placeholder.",
		SummaryDetails: []fakezoom.SummarySection{
			{Label: "Deadlines", Summary: "Answer due in Testcounty."},
			{Label: "Empty", Summary: " "},
			{Summary: "Unlabeled note."},
		},
		NextSteps:      []string{"Send the engagement letter", " "},
		SummaryContent: "Raw text used only when nothing structured exists.",
	})
	r := k.want(k.callContract("meetings.provider.v1", "summary", map[string]string{"ref": "meeting-summary:" + uuid}), 200)
	var sum struct {
		OK     bool
		Result struct{ Text string }
	}
	k.decode(r, &sum)
	want := "Jordan Testwell met Avery Sample about Sample v. Placeholder.\n\nDeadlines:\nAnswer due in Testcounty.\n\nUnlabeled note.\n\nNext steps:\n- Send the engagement letter"
	if !sum.OK || sum.Result.Text != want {
		t.Fatalf("summary text = %q, want %q", sum.Result.Text, want)
	}
}

func TestSettingsSaveAdminOnlyAndCredentialRefresh(t *testing.T) {
	k := installed(t)
	k.stopWorker()
	for _, role := range []string{"attorney", "staff", "accountant", "client"} {
		token := k.ContextFor(role, "phone-zoom", "")
		for _, path := range []string{"/setup", "/api/setup"} {
			k.want(k.As(role).Raw("GET", "/m/phone-zoom"+path, nil, "X-Togavsu-Context-Token", token), 404)
		}
		// Opaque frame API requests carry the viewer context without session cookies.
		k.want(k.NewClient().Raw("POST", "/m/phone-zoom/api/settings", []byte(`{"zoom_client_id":"ignored"}`), "Content-Type", "application/json", "X-Togavsu-Context-Token", token), 404)
	}
	token := k.ContextFor("admin", "phone-zoom", "")
	page := k.want(k.Admin.Raw("GET", "/m/phone-zoom/setup", nil, "X-Togavsu-Context-Token", token), 200)
	csrf := frameCSRF(t, page.Body)
	for _, scope := range zoom.AdminScopes {
		if !strings.Contains(page.Body, scope) {
			t.Fatalf("setup omits %s", scope)
		}
	}
	// The page names the public path the core serves the hook on, every event
	// to subscribe and the scopes those subscriptions need.
	if !strings.Contains(page.Body, "<code>/hooks/phone-zoom/zoom</code>") {
		t.Fatal("setup does not name the public webhook path")
	}
	for _, want := range append(append([]string{}, zoom.WebhookEvents...), zoom.EventScopes...) {
		if !strings.Contains(page.Body, want) {
			t.Fatalf("setup omits %s", want)
		}
	}
	if !strings.Contains(page.Body, "<form") || !strings.Contains(page.Body, `action="/m/phone-zoom/api/settings"`) {
		t.Fatal("setup omits the settings save form")
	}
	if strings.Contains(page.Body, k.creds.ClientSecret) || strings.Contains(page.Body, k.creds.WebhookSecret) {
		t.Fatal("setup reveals secrets")
	}
	// Fetch once to populate the OAuth cache using the original credentials.
	k.want(k.callContract("phone.provider.v1", "staff_mapping", map[string]any{}), 200)
	crcBody := []byte(`{"event":"endpoint.url_validation","payload":{"plainToken":"sample"}}`)
	originalCRC := k.want(k.postZoomSigned(crcBody), 200)
	newCreds := map[string]string{"zoom_account_id": uuid.NewString(), "zoom_client_id": uuid.NewString(), "zoom_client_secret": uuid.NewString(), "zoom_webhook_secret": uuid.NewString(), "inbox_retry_seconds": "2", "transcript_retry_seconds": "3"}
	raw, _ := json.Marshal(newCreds)

	r := k.want(k.Admin.Raw("POST", "/m/phone-zoom/api/settings", raw, "Content-Type", "application/json", "X-Togavsu-Context-Token", token, "X-CSRF-Token", csrf), 200)
	if !strings.Contains(r.Body, `"saved":true`) {
		t.Fatal("settings not saved")
	}
	ts := strconv.FormatInt(time.Now().Unix(), 10)
	newCRC := k.want(k.postZoomHook(crcBody, signZoom(crcBody, newCreds["zoom_webhook_secret"], ts), ts), 200)
	if newCRC.Body == originalCRC.Body {
		t.Fatal("CRC secret did not refresh")
	}
	var crc struct {
		Encrypted string `json:"encryptedToken"`
	}
	k.decode(newCRC, &crc)
	_, want, err := zoom.CRCResponse(newCreds["zoom_webhook_secret"], "sample")
	if err != nil {
		t.Fatal(err)
	}
	if crc.Encrypted != want {
		t.Fatal("new CRC incorrect")
	}
	for _, contract := range []string{"phone.provider.v1", "meetings.provider.v1"} {
		r = k.want(k.callContract(contract, "staff_mapping", map[string]any{}), 200)
		var out struct {
			OK     bool
			Result struct{ Users []map[string]string }
		}
		k.decode(r, &out)
		expected := []map[string]string{{"provider_user_id": "zu_jordan_testwell", "email": "jordan@example-law.test", "display_name": "Jordan Testwell"}}
		if !out.OK || !reflect.DeepEqual(out.Result.Users, expected) {
			t.Fatalf("staff mapping: %s", r.Body)
		}
	}
	oauth := []fakezoom.Request{}
	for _, r := range k.fake.Requests() {
		if r.Path == "/oauth/token" {
			oauth = append(oauth, r)
		}
	}
	if len(oauth) != 2 {
		t.Fatalf("%d OAuth refreshes, want 2", len(oauth))
	}
	last := oauth[len(oauth)-1]
	basic, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(last.Header.Get("Authorization"), "Basic "))
	if err != nil || string(basic) != newCreds["zoom_client_id"]+":"+newCreds["zoom_client_secret"] || last.Query.Get("account_id") != newCreds["zoom_account_id"] {
		t.Fatal("OAuth did not use updated settings")
	}
	values := k.Admin.Must(200, "GET", "/api/v1/modules/phone-zoom/settings", nil)
	if !strings.Contains(values.Body, `"value":"2"`) || !strings.Contains(values.Body, `"value":"3"`) {
		t.Fatal("retry settings not saved")
	}
	bad, _ := json.Marshal(map[string]string{"inbox_retry_seconds": "0"})
	k.want(k.Admin.Raw("POST", "/m/phone-zoom/api/settings", bad, "Content-Type", "application/json", "X-Togavsu-Context-Token", token, "X-CSRF-Token", csrf), 422)
}

func TestSideEffectReceiptsRetentionAndUnavailable(t *testing.T) {
	k := installed(t)
	k.stopWorker()
	body := map[string]any{"request_id": uuid.NewString(), "input": map[string]any{"calendar_event_id": uuid.NewString(), "topic": "Sample v. Placeholder", "start": "2026-11-19T15:00:00Z", "duration_minutes": 30, "host_provider_user_id": "zu_jordan_testwell"}}
	call := func() string {
		return k.want(k.ModuleClient(fixtureID).Do("POST", "/api/v1/modules/contracts/meetings.provider.v1/create_meeting_link", body), 200).Body
	}
	k.fake.Fail("/users/zu_jordan_testwell/meetings", 500)
	assertError(t, call(), "unavailable")
	if k.moduleCount(`SELECT (SELECT count(*) FROM contract_answers)+(SELECT count(*) FROM contract_request_ids)`) != 0 {
		t.Fatal("unavailable response retained")
	}
	k.fake.Fail("/users/zu_jordan_testwell/meetings", 0)
	first := call()
	if first != call() {
		t.Fatal("request_id replay differs")
	}
	if _, err := k.ModuleDB("phone-zoom").Exec(`INSERT INTO contract_request_ids(request_id,operation,result,created_at)VALUES($1,'phone/backfill','{}',now()-interval '8 days')`, uuid.NewString()); err != nil {
		t.Fatal(err)
	}
	if _, err := k.ModuleDB("phone-zoom").Exec(`INSERT INTO contract_answers(sender,request_id,operation,result,created_at)VALUES('phone',$1,'phone/backfill','{}',now()-interval '8 days')`, uuid.NewString()); err != nil {
		t.Fatal(err)
	}
	call()
	if k.moduleCount(`SELECT (SELECT count(*) FROM contract_answers WHERE created_at<now()-interval '7 days')+(SELECT count(*) FROM contract_request_ids WHERE created_at<now()-interval '7 days')`) != 0 {
		t.Fatal("old receipt not purged")
	}
	in := body["input"].(map[string]any)
	in["start"] = "2026-11-19"
	body["request_id"] = uuid.NewString()
	assertError(t, call(), "invalid_input")
}

func TestCoreContractLimitReadAndProductionDownload(t *testing.T) {
	k := installed(t)
	k.stopWorker()
	r := k.ModuleClient("phone-zoom").Must(200, "GET", "/api/v1/settings/modules.contract_call_max_bytes", nil)
	if r.JSON["value"] == nil {
		t.Fatalf("core limit missing: %s", r.Body)
	}
	k.fake.SetVoicemail("vm-limit", 999, "", "")
	k.fake.SetAudio("voicemail", "vm-limit", bytes.Repeat([]byte("synthetic audio"), 100))
	k.Admin.Must(200, "PATCH", "/api/v1/settings/modules.contract_call_max_bytes", map[string]any{"value": 4096})
	out := k.want(k.callContract("phone.provider.v1", "artifact", map[string]string{"ref": "voicemail:vm-limit"}), 200)
	if out.JSON["ok"] != true {
		t.Fatalf("production limit read did not permit download: %s", out.Body)
	}
	k.Admin.Must(200, "PATCH", "/api/v1/settings/modules.contract_call_max_bytes", map[string]any{"value": 1024})
	assertError(t, k.callContract("phone.provider.v1", "artifact", map[string]string{"ref": "voicemail:vm-limit"}).Body, "too_large")
	k.ModuleClient("phone-zoom").Must(403, "GET", "/api/v1/settings/smtp.password", nil)
}

func TestSetupSettingsWriteThroughCore(t *testing.T) {
	k := installed(t)
	k.stopWorker()
	token := k.ContextFor("admin", "phone-zoom", "")
	setup := k.want(k.Admin.Raw("GET", "/m/phone-zoom/setup", nil, "X-Togavsu-Context-Token", token), 200)
	csrf := frameCSRF(t, setup.Body)
	if csrf == k.Admin.CSRF {
		t.Fatal("setup exposed the core session CSRF token")
	}
	// The core now rejects ordinary session tokens on module frame writes.
	refused := k.want(k.Admin.Raw("POST", "/m/phone-zoom/api/settings", []byte(`{"inbox_retry_seconds":"2"}`), "Content-Type", "application/json", "X-Togavsu-Context-Token", token), 403)
	if refused.JSON["code"] != "csrf_required" {
		t.Fatalf("wrong refusal: %s", refused.Body)
	}
	r := k.want(k.Admin.Raw("POST", "/m/phone-zoom/api/settings", []byte(`{"inbox_retry_seconds":"2"}`), "Content-Type", "application/json", "X-Togavsu-Context-Token", token, "X-CSRF-Token", csrf), 200)
	if r.JSON["saved"] != true {
		t.Fatal("settings save was not acknowledged")
	}
	form := url.Values{"csrf": {csrf}, "inbox_retry_seconds": {"3"}, "context": {token}, "_return": {"/setup"}}
	page := k.want(k.Admin.Raw("POST", "/m/phone-zoom/api/settings", []byte(form.Encode()), "Content-Type", "application/x-www-form-urlencoded", "X-CSRF-Token", ""), 303)
	if !strings.HasPrefix(page.Loc, "/m/phone-zoom/setup?") {
		t.Fatal("successful form save did not return to setup")
	}
	values := k.ModuleClient("phone-zoom").Must(200, "GET", "/api/v1/modules/phone-zoom/settings", nil)
	if !strings.Contains(values.Body, `"value":"3"`) {
		t.Fatal("form did not persist settings")
	}
	// A failed core save must render an error page, with or without a return path.
	k.faults.mu.Lock()
	k.faults.failSettings = true
	k.faults.mu.Unlock()
	for _, withReturn := range []bool{true, false} {
		if !withReturn {
			form.Del("_return")
		}
		page = k.want(k.Admin.Raw("POST", "/m/phone-zoom/api/settings", []byte(form.Encode()), "Content-Type", "application/x-www-form-urlencoded", "X-CSRF-Token", ""), 502)
		if !strings.Contains(page.Body, "<!doctype html>") {
			t.Fatal("form failure did not render an error page")
		}
	}
}

func TestOwnSettingsRequiresAdminContextAndOwnModule(t *testing.T) {
	k := installed(t)
	k.stopWorker()
	bot := k.ModuleClient("phone-zoom")
	values := map[string]string{"inbox_retry_seconds": "2"}
	bot.Must(403, "PUT", "/api/v1/modules/phone-zoom/own-settings", values)
	for _, role := range []string{"attorney", "staff", "accountant", "client"} {
		token := k.ContextFor(role, "phone-zoom", "")
		k.want(bot.Do("PUT", "/api/v1/modules/phone-zoom/own-settings", values, "X-Togavsu-Context-Token", token), 403)
	}
	token := k.ContextFor("admin", "phone-zoom", "")
	k.want(bot.Do("PUT", "/api/v1/modules/phone-zoom/own-settings", map[string]string{"undeclared": "refused"}, "X-Togavsu-Context-Token", token), 400)
	k.want(bot.Do("PUT", "/api/v1/modules/phone/own-settings", values, "X-Togavsu-Context-Token", token), 403)
	k.want(bot.Do("PUT", "/api/v1/modules/phone-zoom/settings", values, "X-Togavsu-Context-Token", token), 403)
}

func TestRetryKeepsSuccessfulPushCheckpoint(t *testing.T) {
	k := installed(t)
	k.stopWorker()
	k.faults.mu.Lock()
	k.faults.failOnAttempt = 2
	k.faults.mu.Unlock()
	body, _ := json.Marshal(zoomEvent("phone.recording_completed", map[string]any{"call_id": "call-checkpoint", "recordings": []any{map[string]any{"id": "checkpoint-1"}, map[string]any{"id": "checkpoint-2"}}}))
	k.want(k.postZoomSigned(body), 200)
	if _, err := k.server.ProcessNextInbox(context.Background()); err != nil {
		t.Fatal(err)
	}
	k.deliverAndWait(t, 1)
	if k.moduleCount(`SELECT count(*) FROM webhook_inbox WHERE status='failed' AND delivered_count=1`) != 1 {
		t.Fatal("first success not checkpointed")
	}
	if _, err := k.ModuleDB("phone-zoom").Exec(`UPDATE webhook_inbox SET next_attempt_at=now()`); err != nil {
		t.Fatal(err)
	}
	if _, err := k.server.ProcessNextInbox(context.Background()); err != nil {
		t.Fatal(err)
	}
	k.deliverAndWait(t, 2)
	k.faults.mu.Lock()
	attempts := k.faults.attempts
	k.faults.mu.Unlock()
	if attempts != 3 || k.cons.Count() != 2 {
		t.Fatal("successful push repeated on retry")
	}
}

func TestVoicemailNoneStopsPolling(t *testing.T) {
	k := installed(t)
	k.stopWorker()
	k.fake.SetVoicemail("vm-none-poll", 999, "", "")
	body, _ := json.Marshal(zoomEvent("phone.voicemail_received", map[string]any{"id": "vm-none-poll", "call_id": "call-none"}))
	k.want(k.postZoomSigned(body), 200)
	if _, err := k.server.ProcessNextInbox(context.Background()); err != nil {
		t.Fatal(err)
	}
	if k.moduleCount(`SELECT count(*) FROM pending_transcripts`) != 0 {
		t.Fatal("none transcript queued for polling")
	}
	if _, err := k.ModuleDB("phone-zoom").Exec(`UPDATE pending_transcripts SET next_check_at=now()`); err != nil {
		t.Fatal(err)
	}
	if _, err := k.server.CheckNextTranscript(context.Background()); err != nil {
		t.Fatal(err)
	}
	k.deliverAndWait(t, 1)
	if k.moduleCount(`SELECT count(*) FROM pending_transcripts`) != 0 || k.cons.Count() != 1 {
		t.Fatal("none transcript was retried or re-emitted")
	}
	assertTranscript(t, k.callContract("phone.provider.v1", "transcript", map[string]string{"ref": "voicemail:vm-none-poll"}).Body, false, "none")
}

func TestVoicemailReadyOnArrivalEmitsOnce(t *testing.T) {
	k := installed(t)
	k.stopWorker()
	k.fake.SetVoicemail("vm-ready", 2, "Avery Sample message", "")
	body, _ := json.Marshal(zoomEvent("phone.voicemail_received", map[string]any{"id": "vm-ready", "call_id": "call-ready"}))
	k.want(k.postZoomSigned(body), 200)
	if did, err := k.server.ProcessNextInbox(context.Background()); err != nil || !did {
		t.Fatalf("process: %v", err)
	}
	if k.moduleCount(`SELECT count(*) FROM pending_transcripts`) != 0 {
		t.Fatal("ready transcript queued for polling")
	}
	if did, err := k.server.CheckNextTranscript(context.Background()); err != nil || did {
		t.Fatalf("ready transcript polled: %v", err)
	}
	k.deliverAndWait(t, 1)
	if k.cons.Count() != 1 {
		t.Fatal("ready voicemail emitted more than once")
	}
	assertTranscript(t, k.callContract("phone.provider.v1", "transcript", map[string]string{"ref": "voicemail:vm-ready"}).Body, true, "")
}

func TestExpiredVoicemailStopsPolling(t *testing.T) {
	for _, status := range []int{404, 410} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			k := installed(t)
			k.stopWorker()
			k.fake.SetVoicemail("vm-expired", 1, "", "")
			body, _ := json.Marshal(zoomEvent("phone.voicemail_received", map[string]any{"id": "vm-expired", "call_id": "call-expired"}))
			k.want(k.postZoomSigned(body), 200)
			if _, err := k.server.ProcessNextInbox(context.Background()); err != nil {
				t.Fatal(err)
			}
			if k.moduleCount(`SELECT count(*) FROM pending_transcripts`) != 1 {
				t.Fatal("pending voicemail not queued")
			}
			k.fake.Fail("/phone/voice_mails/vm-expired", status)
			if _, err := k.ModuleDB("phone-zoom").Exec(`UPDATE pending_transcripts SET next_check_at=now()`); err != nil {
				t.Fatal(err)
			}
			if did, err := k.server.CheckNextTranscript(context.Background()); err != nil || !did {
				t.Fatalf("poll: %v", err)
			}
			if k.moduleCount(`SELECT count(*) FROM pending_transcripts`) != 0 {
				t.Fatal("expired voicemail still pending")
			}
			k.deliverAndWait(t, 1)
			if k.cons.Count() != 1 {
				t.Fatal("expired voicemail re-emitted")
			}
		})
	}
}

func TestWorkerReadsSettingsOncePerPass(t *testing.T) {
	k := installed(t)
	k.stopWorker()
	k.Admin.Must(200, "PUT", "/api/v1/modules/phone-zoom/settings", map[string]string{"inbox_retry_seconds": "86400"})
	for _, id := range []string{"vm-pass-ready", "vm-pass-pending"} {
		status := 1
		if id == "vm-pass-ready" {
			status = 2
		}
		k.fake.SetVoicemail(id, status, "Avery Sample message", "")
		body, _ := json.Marshal(zoomEvent("phone.voicemail_received", map[string]any{"id": id, "call_id": "call-" + id}))
		k.want(k.postZoomSigned(body), 200)
	}
	k.fake.SetVoicemail("vm-pass-poll", 2, "Avery Sample message", "")
	data := zoom.MapEvents("phone.voicemail_received", zoomEvent("phone.voicemail_received", map[string]any{"id": "vm-pass-poll", "call_id": "call-pass-poll"}))[0].Data
	raw, err := json.Marshal(data)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := k.ModuleDB("phone-zoom").Exec(`INSERT INTO pending_transcripts(ref,event_data,next_check_at)VALUES('voicemail:vm-pass-poll',$1::jsonb,now())`, string(raw)); err != nil {
		t.Fatal(err)
	}
	k.faults.mu.Lock()
	before := k.faults.settingsReads
	k.faults.mu.Unlock()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); k.server.RunWorker(ctx) }()
	t.Cleanup(func() { cancel(); <-done })
	for k.moduleCount(`SELECT count(*) FROM webhook_inbox WHERE status='processed'`) != 2 || k.moduleCount(`SELECT count(*) FROM pending_transcripts WHERE ref='voicemail:vm-pass-poll'`) != 0 {
		time.Sleep(20 * time.Millisecond)
	}
	k.deliverAndWait(t, 3)
	cancel()
	<-done
	k.faults.mu.Lock()
	reads := k.faults.settingsReads - before
	k.faults.mu.Unlock()
	if reads != 1 {
		t.Fatalf("worker pass read settings %d times, want 1 including cold OAuth refresh", reads)
	}
	if k.moduleCount(`SELECT count(*) FROM pending_transcripts`) != 1 {
		t.Fatal("pending voicemail not scheduled")
	}
}

func TestCoreSuppliesManifestRetryDefaults(t *testing.T) {
	k := newKit(t)
	k.Install(k.signed)
	k.ApproveAll("phone-zoom")
	k.stopWorker()
	resp := k.ModuleClient("phone-zoom").Must(200, "GET", "/api/v1/modules/phone-zoom/settings", nil)
	var settings []struct{ Key, Value string }
	k.decode(resp, &settings)
	found := map[string]string{}
	for _, setting := range settings {
		found[setting.Key] = setting.Value
	}
	if found["inbox_retry_seconds"] != "30" || found["transcript_retry_seconds"] != "60" {
		t.Fatal("core does not return the manifest retry defaults")
	}
}

// frameCSRF reads the token delivered by a real authenticated module-frame GET.
func frameCSRF(t *testing.T, page string) string {
	t.Helper()
	match := regexp.MustCompile(`name="csrf" value="([^"]+)"`).FindStringSubmatch(page)
	if len(match) != 2 {
		t.Fatal("setup form omits the frame CSRF token")
	}
	return html.UnescapeString(match[1])
}
