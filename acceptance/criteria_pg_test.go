package acceptance

import (
	"encoding/json"
	"net/http"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/CharitonMedia/togavsu-phone-zoom/internal/zoom"
	"github.com/google/uuid"
)

// MOD-ZOM-01: CRC answers correctly; a bad signature or stale timestamp is stored
// dismissed and makes no call / no contract event.
func TestMODZOM01WebhookCRCAndDismiss(t *testing.T) {
	k := installed(t)
	k.needs("CORE-07", "CORE-31")

	plain := "plain-token-avery-sample"
	crcBody, _ := json.Marshal(map[string]any{
		"event": "endpoint.url_validation",
		"payload": map[string]any{
			"plainToken": plain,
		},
	})
	r := k.postZoomSigned(crcBody)
	k.want(r, http.StatusOK)
	var crc struct {
		PlainToken     string `json:"plainToken"`
		EncryptedToken string `json:"encryptedToken"`
	}
	k.decode(r, &crc)
	wantPlain, wantEnc, err := zoom.CRCResponse(k.creds.WebhookSecret, plain)
	if err != nil {
		t.Fatal(err)
	}
	if crc.PlainToken != wantPlain || crc.EncryptedToken != wantEnc {
		t.Fatalf("CRC plain=%q enc=%q, want plain=%q enc=%q", crc.PlainToken, crc.EncryptedToken, wantPlain, wantEnc)
	}

	k.cons.Clear()
	baseDismissed := k.moduleCount(`SELECT count(*) FROM webhook_inbox WHERE status = 'dismissed'`)

	badBody, _ := json.Marshal(zoomEvent("phone.callee_call_log_completed", map[string]any{
		"user_id": "zu_jordan_testwell",
		"call_logs": []any{
			map[string]any{
				"id": "log-bad", "call_id": "call-bad", "direction": "inbound",
				"result": "Call connected", "caller_number": "+15555550100",
				"caller_name": "Avery Sample", "duration": float64(30),
			},
		},
	}))
	ts := strconv.FormatInt(time.Now().UTC().Unix(), 10)
	k.want(k.postZoomHook(badBody, signZoom(badBody, uuid.NewString(), ts), ts), http.StatusOK)
	k.DeliverEvents()
	if k.moduleCount(`SELECT count(*) FROM webhook_inbox WHERE status = 'dismissed'`) != baseDismissed+1 {
		t.Fatal("bad signature was not stored dismissed")
	}
	if k.cons.Count() != 0 {
		t.Fatalf("bad signature delivered contract events: %v", k.cons.Events())
	}

	staleBody, _ := json.Marshal(zoomEvent("phone.callee_call_log_completed", map[string]any{
		"user_id": "zu_jordan_testwell",
		"call_logs": []any{
			map[string]any{
				"id": "log-stale", "call_id": "call-stale", "direction": "inbound",
				"result": "Call connected", "caller_number": "+15555550100",
				"caller_name": "Avery Sample", "duration": float64(30),
			},
		},
	}))
	staleTS := strconv.FormatInt(time.Now().UTC().Add(-6*time.Minute).Unix(), 10)
	k.want(k.postZoomHook(staleBody, signZoom(staleBody, k.creds.WebhookSecret, staleTS), staleTS), http.StatusOK)
	k.DeliverEvents()
	if k.moduleCount(`SELECT count(*) FROM webhook_inbox WHERE status = 'dismissed'`) != baseDismissed+2 {
		t.Fatal("stale timestamp was not stored dismissed")
	}
	if k.cons.Count() != 0 {
		t.Fatalf("stale timestamp delivered contract events: %v", k.cons.Events())
	}
}

// MOD-ZOM-02: each fake phone and meeting event becomes the right contract event.
func TestMODZOM02ContractEvents(t *testing.T) {
	k := installed(t)
	k.needs("CORE-07", "CORE-31")
	k.cons.Clear()

	cases := []struct {
		name   string
		event  string
		object map[string]any
		action string // substring of EventPayload.Action
		check  func(t *testing.T, data map[string]any)
	}{
		{
			name:  "call.completed",
			event: "phone.callee_call_log_completed",
			object: map[string]any{
				"user_id": "zu_jordan_testwell",
				"call_logs": []any{
					map[string]any{
						"id": "log-1", "call_id": "call-avery-1", "direction": "inbound",
						"result": "Call connected", "caller_number": "+15555550100",
						"caller_name": "Avery Sample", "callee_number": "+15555550101",
						"date_time": "2026-09-01T14:00:00Z", "call_end_time": "2026-09-01T14:01:00Z",
						"duration": float64(60), "has_voicemail": false,
					},
				},
			},
			action: "call.completed",
			check: func(t *testing.T, data map[string]any) {
				t.Helper()
				if data["provider_call_id"] != "call-avery-1" {
					t.Fatalf("provider_call_id=%v", data["provider_call_id"])
				}
				if data["direction"] != "inbound" || data["result"] != "connected" {
					t.Fatalf("direction/result=%v/%v", data["direction"], data["result"])
				}
				if data["external_number_raw"] != "+15555550100" || data["external_name"] != "Avery Sample" {
					t.Fatalf("external=%v/%v", data["external_number_raw"], data["external_name"])
				}
				if data["provider"] != "phone-zoom" {
					t.Fatalf("provider=%v", data["provider"])
				}
			},
		},
		{
			name: "call.completed outbound", event: "phone.caller_call_log_completed", action: "call.completed",
			object: map[string]any{"user_id": "zu_jordan_testwell", "call_logs": []any{map[string]any{"id": "log-out-1", "call_id": "call-riley-1", "direction": "outbound", "result": "Busy", "caller_number": "+15555550101", "callee_number": "+15555550102", "callee_name": "Riley Placeholder", "date_time": "2026-09-01T16:00:00Z", "call_end_time": "2026-09-01T16:01:00Z", "duration": float64(60), "has_voicemail": false}}},
			check: func(t *testing.T, data map[string]any) {
				t.Helper()
				if data["direction"] != "outbound" {
					t.Fatal("outbound event lost")
				}
			},
		},
		{
			name:  "voicemail.ready",
			event: "phone.voicemail_received",
			object: map[string]any{
				"id": "vm-avery-1", "call_id": "call-vm-1", "call_log_id": "log-vm-1",
				"callee_user_id": "zu_jordan_testwell", "caller_number": "+15555550100",
				"caller_name": "Avery Sample", "date_time": "2026-09-02T10:00:00Z",
				"duration": float64(12), "download_url": "https://example-law.test/vm-avery-1",
			},
			action: "voicemail.ready",
			check: func(t *testing.T, data map[string]any) {
				t.Helper()
				if data["provider_call_id"] != "call-vm-1" || data["transcript_ref"] != "voicemail:vm-avery-1" {
					t.Fatalf("%v", data)
				}
			},
		},
		{
			name:  "recording.ready",
			event: "phone.recording_completed",
			object: map[string]any{
				"call_id": "call-rec-1",
				"recordings": []any{
					map[string]any{
						"id": "rec-avery-1", "call_id": "call-rec-1",
						"download_url": "https://example-law.test/rec-avery-1",
					},
				},
			},
			action: "recording.ready",
			check: func(t *testing.T, data map[string]any) {
				t.Helper()
				if data["provider_call_id"] != "call-rec-1" || data["recording_id"] != "rec-avery-1" {
					t.Fatalf("%v", data)
				}
				if data["transcript_ref"] != "recording:rec-avery-1" {
					t.Fatalf("transcript_ref=%v", data["transcript_ref"])
				}
			},
		},
		{
			name:   "meeting.started",
			event:  "meeting.started",
			object: meetingObject(),
			action: "meeting.started",
			check: func(t *testing.T, data map[string]any) {
				t.Helper()
				if data["provider_meeting_id"] != "81234567890" {
					t.Fatalf("provider_meeting_id=%v", data["provider_meeting_id"])
				}
			},
		},
		{
			name:  "meeting.ended",
			event: "meeting.ended",
			object: func() map[string]any {
				o := meetingObject()
				o["end_time"] = "2026-09-01T15:45:00Z"
				o["duration"] = float64(45)
				return o
			}(),
			action: "meeting.ended",
			check: func(t *testing.T, data map[string]any) {
				t.Helper()
				if data["actual_end_at"] != "2026-09-01T15:45:00Z" {
					t.Fatalf("actual_end_at=%v", data["actual_end_at"])
				}
			},
		},
		{
			name:  "meeting.participant joined",
			event: "meeting.participant_joined",
			object: func() map[string]any {
				o := meetingObject()
				o["participant"] = map[string]any{
					"participant_uuid": "pu-avery", "user_id": "zu_jordan_testwell",
					"user_name": "Avery Sample", "email": "avery@example-law.test",
					"join_time": "2026-09-01T15:01:00Z",
				}
				return o
			}(),
			action: "meeting.participant",
			check: func(t *testing.T, data map[string]any) {
				t.Helper()
				if data["action"] != "joined" || data["display_name"] != "Avery Sample" {
					t.Fatalf("%v", data)
				}
			},
		},
		{
			name:  "meeting.participant left",
			event: "meeting.participant_left",
			object: func() map[string]any {
				o := meetingObject()
				o["participant"] = map[string]any{
					"id": "pu-riley", "user_name": "Riley Placeholder",
					"leave_time": "2026-09-01T15:30:00Z",
				}
				return o
			}(),
			action: "meeting.participant",
			check: func(t *testing.T, data map[string]any) {
				t.Helper()
				if data["action"] != "left" {
					t.Fatalf("%v", data)
				}
			},
		},
		{
			name:  "meeting.recording.ready",
			event: "recording.completed",
			object: func() map[string]any {
				o := meetingObject()
				o["recording_files"] = []any{
					map[string]any{
						"id": "mrec-1", "file_type": "MP4",
						"download_url": "https://example-law.test/mrec-1.mp4",
					},
				}
				return o
			}(),
			action: "meeting.recording.ready",
			check: func(t *testing.T, data map[string]any) {
				t.Helper()
				if data["transcript_ref"] != "meeting-transcript:mtg-uuid-avery" {
					t.Fatalf("transcript_ref=%v", data["transcript_ref"])
				}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			before := k.cons.Count()
			body, _ := json.Marshal(zoomEvent(tc.event, tc.object))
			k.want(k.postZoomSigned(body), http.StatusOK)
			k.deliverAndWait(t, before+1)
			ev := findEvent(k.cons.Events()[before:], tc.action)
			if ev == nil {
				t.Fatalf("no event containing %q in %v", tc.action, k.cons.Events()[before:])
			}
			action, _ := ev["event"].(string)
			if !strings.Contains(action, tc.action) {
				t.Fatalf("action=%q", action)
			}
			data, _ := ev["data"].(map[string]any)
			if data == nil {
				t.Fatalf("missing data: %v", ev)
			}
			assertContractEventFields(t, tc.event, data)
			tc.check(t, data)
		})
	}
}

// MOD-ZOM-03: voicemail transcript pending / ready / none.
func TestMODZOM03VoicemailTranscript(t *testing.T) {
	k := installed(t)
	k.needs("CORE-31")

	k.fake.SetVoicemail("vm-pending", 1, "", "")
	r := k.want(k.callContract("phone.provider.v1", "transcript", map[string]any{"ref": "voicemail:vm-pending"}), http.StatusOK)
	assertTranscript(t, r.Body, false, "pending")

	k.fake.SetVoicemail("vm-ready", 2, "Avery Sample left a message about Sample v. Placeholder.", "")
	r = k.want(k.callContract("phone.provider.v1", "transcript", map[string]any{"ref": "voicemail:vm-ready"}), http.StatusOK)
	assertTranscript(t, r.Body, true, "")

	k.fake.SetVoicemail("vm-none", 999, "", "")
	r = k.want(k.callContract("phone.provider.v1", "transcript", map[string]any{"ref": "voicemail:vm-none"}), http.StatusOK)
	assertTranscript(t, r.Body, false, "none")
}

// MOD-ZOM-04: recording transcript refused with Zoom code 12001 → pending (Doc Tender fallback).
func TestMODZOM04RecordingTranscriptRefused(t *testing.T) {
	k := installed(t)
	k.needs("CORE-31")

	k.fake.RefuseRecordingTranscript("rec-disabled", 12001)
	r := k.want(k.callContract("phone.provider.v1", "transcript", map[string]any{"ref": "recording:rec-disabled"}), http.StatusOK)
	assertTranscript(t, r.Body, false, "pending")
}

// MOD-ZOM-05: place call returns an address that opens the Zoom app with the number;
// an invalid number is refused, and the softphone operation answers unsupported.
func TestMODZOM05PlaceCallOpensZoomApp(t *testing.T) {
	k := installed(t)
	k.needs("CORE-31")
	// With the worker stopped, any request the fake Zoom server receives from here
	// on was made by the operations under test.
	k.stopWorker()
	before := len(k.fake.Requests())

	r := k.want(k.callContract("phone.provider.v1", "place_call", map[string]any{"provider_user_id": "zu_jordan_testwell", "to_e164": "+15555550100"}), http.StatusOK)
	var env struct {
		OK     bool `json:"ok"`
		Result struct {
			Accepted *bool  `json:"accepted"`
			OpenURL  string `json:"open_url"`
		} `json:"result"`
	}
	k.decode(r, &env)
	if !env.OK || env.Result.Accepted == nil || *env.Result.Accepted {
		t.Fatalf("place_call must answer ok with accepted false, because Zoom hasn't placed the call: %s", r.Body)
	}
	if env.Result.OpenURL != "zoomphonecall://+15555550100" {
		t.Fatalf("open_url=%q, want exactly zoomphonecall://+15555550100", env.Result.OpenURL)
	}

	for name, number := range map[string]any{
		"no plus sign":   "15555550100",
		"letters":        "+1555555O1OO",
		"added query":    "+15555550100?x=1",
		"added path":     "+15555550100/extra",
		"added fragment": "+15555550100#x",
		"spaces":         " +15555550100",
		"empty":          "",
		"not a string":   15555550100,
		"too short":      "+15555",
		"leading zero":   "+05555550100",
	} {
		r := k.want(k.callContract("phone.provider.v1", "place_call", map[string]any{"provider_user_id": "zu_jordan_testwell", "to_e164": number}), http.StatusOK)
		if !strings.Contains(r.Body, `"invalid_input"`) || strings.Contains(r.Body, "open_url") || strings.Contains(r.Body, "zoomphonecall") {
			t.Fatalf("%s: want invalid_input and no address; got %s", name, r.Body)
		}
	}
	r = k.want(k.callContract("phone.provider.v1", "place_call", map[string]any{"provider_user_id": "zu_jordan_testwell"}), http.StatusOK)
	if !strings.Contains(r.Body, `"invalid_input"`) {
		t.Fatalf("a missing number must be invalid_input; got %s", r.Body)
	}

	r = k.want(k.callContract("phone.provider.v1", "softphone", map[string]any{}), http.StatusOK)
	if !strings.Contains(r.Body, `"ok":false`) || !strings.Contains(r.Body, `"unsupported"`) || !strings.Contains(r.Body, "Zoom calls open in the Zoom app.") || strings.Contains(r.Body, "embed_url") {
		t.Fatalf("softphone must answer unsupported in plain words; got %s", r.Body)
	}

	if after := k.fake.Requests(); len(after) != before {
		t.Fatalf("place_call or softphone made a Zoom request: %v", after[before:])
	}
}

// MOD-ZOM-06: create_meeting_link returns join_url and provider_meeting_id from the fake.
func TestMODZOM06CreateMeetingLink(t *testing.T) {
	k := installed(t)
	k.needs("CORE-31")

	calendar := k.Admin.Must(http.StatusCreated, "POST", "/api/v1/calendar-events", map[string]any{"title": "Sample v. Placeholder consult", "kind": "client_meeting", "starts_at": "2026-09-10T15:00:00Z", "ends_at": "2026-09-10T15:30:00Z"})
	calendarID, ok := calendar.JSON["id"].(string)
	if !ok {
		t.Fatal("calendar event has no id")
	}
	k.fake.SetMeeting("zu_jordan_testwell", "https://example-law.test/j/5551002003", "5551002003")
	r := k.want(k.callContract("meetings.provider.v1", "create_meeting_link", map[string]any{
		"calendar_event_id":     calendarID,
		"topic":                 "Sample v. Placeholder consult",
		"start":                 "2026-09-10T15:00:00Z",
		"duration_minutes":      30,
		"host_provider_user_id": "zu_jordan_testwell",
	}), http.StatusOK)
	var env struct {
		OK     bool `json:"ok"`
		Result struct {
			JoinURL           string `json:"join_url"`
			ProviderMeetingID string `json:"provider_meeting_id"`
		} `json:"result"`
	}
	k.decode(r, &env)
	if !env.OK {
		t.Fatalf("create_meeting_link not ok: %s", r.Body)
	}
	if env.Result.JoinURL != "https://example-law.test/j/5551002003" {
		t.Fatalf("join_url=%q", env.Result.JoinURL)
	}
	if env.Result.ProviderMeetingID != "5551002003" {
		t.Fatalf("provider_meeting_id=%q", env.Result.ProviderMeetingID)
	}
	// The signed fixture acts as the phone consumer: only that consumer writes
	// the join URL on the core calendar record; the provider cannot write it.
	k.ModuleClient(fixtureID).Must(http.StatusOK, "PATCH", "/api/v1/calendar-events/"+calendarID, map[string]string{"location": env.Result.JoinURL})
	updated := k.Admin.Must(http.StatusOK, "GET", "/api/v1/calendar-events/"+calendarID, nil)
	if updated.JSON["location"] != env.Result.JoinURL {
		t.Fatal("phone fixture did not persist calendar join address")
	}

}

// MOD-ZOM-07: no test reaches zoom.us; the fake answers every Zoom call.
func TestMODZOM07NoZoomUS(t *testing.T) {
	k := installed(t)
	k.needs("CORE-31")

	k.fake.RecordRequests()
	k.fake.SetMeeting("zu_jordan_testwell", "https://example-law.test/j/9001", "9001")
	k.want(k.callContract("meetings.provider.v1", "create_meeting_link", map[string]any{
		"topic":                 "Sample v. Placeholder",
		"start":                 "2026-11-19T15:00:00Z",
		"host_provider_user_id": "zu_jordan_testwell",
		"duration_minutes":      30,
	}), http.StatusOK)

	reqs := k.fake.Requests()
	if len(reqs) == 0 {
		t.Fatal("fake recorded no Zoom HTTP")
	}
	for _, req := range reqs {
		if strings.Contains(req.Path, "zoom.us") || strings.Contains(strings.ToLower(req.Path), "zoom.us") {
			t.Fatalf("request path mentions zoom.us: %s", req.Path)
		}
	}

	// The fake's own client refuses production Zoom hosts.
	_, err := k.fake.Client().Get("https://zoom.us/oauth/token")
	if err == nil || !strings.Contains(err.Error(), "refuse host") {
		t.Fatalf("fake Client should refuse zoom.us: %v", err)
	}
	_, err = k.fake.Client().Get("https://api.zoom.us/v2/users")
	if err == nil || !strings.Contains(err.Error(), "refuse host") {
		t.Fatalf("fake Client should refuse api.zoom.us: %v", err)
	}
}

func zoomEvent(event string, object map[string]any) map[string]any {
	return map[string]any{
		"event": event,
		"payload": map[string]any{
			"account_id": "acct-example-law",
			"object":     object,
		},
		"event_ts": time.Now().UTC().UnixMilli(),
	}
}

func meetingObject() map[string]any {
	return map[string]any{
		"id": float64(81234567890), "uuid": "mtg-uuid-avery", "host_id": "zu_jordan_testwell",
		"topic": "Sample v. Placeholder consult", "type": float64(2),
		"start_time": "2026-09-01T15:00:00Z",
	}
}

func findEvent(events []map[string]any, actionSub string) map[string]any {
	for _, ev := range events {
		action, _ := ev["event"].(string)
		if strings.Contains(action, actionSub) {
			return ev
		}
	}
	return nil
}

func assertTranscript(t *testing.T, body string, available bool, reason string) {
	t.Helper()
	var env struct {
		OK     bool `json:"ok"`
		Result struct {
			Available bool    `json:"available"`
			Text      *string `json:"text"`
			Reason    *string `json:"reason"`
		} `json:"result"`
	}
	if err := json.Unmarshal([]byte(body), &env); err != nil {
		t.Fatalf("not JSON: %s", body)
	}
	if !env.OK {
		t.Fatalf("transcript not ok: %s", body)
	}
	if env.Result.Available != available {
		t.Fatalf("available=%v want %v: %s", env.Result.Available, available, body)
	}
	if reason == "" {
		if env.Result.Reason != nil && *env.Result.Reason != "" {
			t.Fatalf("reason=%v want nil/empty: %s", env.Result.Reason, body)
		}
		if env.Result.Text == nil || *env.Result.Text == "" {
			t.Fatalf("want text: %s", body)
		}
		return
	}
	if env.Result.Reason == nil || *env.Result.Reason != reason {
		t.Fatalf("reason=%v want %q: %s", env.Result.Reason, reason, body)
	}
}

// Contract values are asserted independently of the mapper, including null fields.
func assertContractEventFields(t *testing.T, event string, data map[string]any) {
	t.Helper()
	expected := map[string]any{"provider": "phone-zoom", "source_event": event}
	add := func(m map[string]any) {
		for k, v := range m {
			expected[k] = v
		}
	}
	switch event {
	case "phone.callee_call_log_completed":
		add(map[string]any{"provider_call_id": "call-avery-1", "provider_call_log_id": "log-1", "provider_user_id": "zu_jordan_testwell", "direction": "inbound", "result": "connected", "external_number_raw": "+15555550100", "external_name": "Avery Sample", "started_at": "2026-09-01T14:00:00Z", "ended_at": "2026-09-01T14:01:00Z", "duration_seconds": float64(60), "has_voicemail": false, "backfilled": false})
	case "phone.caller_call_log_completed":
		add(map[string]any{"provider_call_id": "call-riley-1", "provider_call_log_id": "log-out-1", "provider_user_id": "zu_jordan_testwell", "direction": "outbound", "result": "busy", "external_number_raw": "+15555550102", "external_name": "Riley Placeholder", "started_at": "2026-09-01T16:00:00Z", "ended_at": "2026-09-01T16:01:00Z", "duration_seconds": float64(60), "has_voicemail": false, "backfilled": false})
	case "phone.voicemail_received":
		add(map[string]any{"provider_call_id": "call-vm-1", "provider_call_log_id": "log-vm-1", "provider_user_id": "zu_jordan_testwell", "external_number_raw": "+15555550100", "external_name": "Avery Sample", "occurred_at": "2026-09-02T10:00:00Z", "duration_seconds": float64(12), "audio_ref": "voicemail:vm-avery-1", "transcript_ref": "voicemail:vm-avery-1"})
	case "phone.recording_completed":
		add(map[string]any{"provider_call_id": "call-rec-1", "recording_id": "rec-avery-1", "audio_ref": "recording:rec-avery-1", "transcript_ref": "recording:rec-avery-1"})
	default:
		add(map[string]any{"provider_meeting_id": "81234567890", "provider_meeting_instance_id": "mtg-uuid-avery", "host_provider_user_id": "zu_jordan_testwell", "topic": "Sample v. Placeholder consult", "meeting_type": "scheduled", "scheduled_start_at": "2026-09-01T15:00:00Z", "actual_start_at": "2026-09-01T15:00:00Z", "actual_end_at": nil, "duration_minutes": nil})
		switch event {
		case "meeting.ended":
			expected["actual_end_at"] = "2026-09-01T15:45:00Z"
			expected["duration_minutes"] = float64(45)
		case "meeting.participant_joined":
			add(map[string]any{"action": "joined", "participant_id": "pu-avery", "email": "avery@example-law.test", "display_name": "Avery Sample", "join_time": "2026-09-01T15:01:00Z", "leave_time": nil, "provider_user_id": "zu_jordan_testwell"})
		case "meeting.participant_left":
			add(map[string]any{"action": "left", "participant_id": "pu-riley", "email": nil, "display_name": "Riley Placeholder", "join_time": nil, "leave_time": "2026-09-01T15:30:00Z", "provider_user_id": ""})
		case "recording.completed":
			add(map[string]any{"recording_refs": []any{map[string]any{"ref": "mtg-rec:mtg-uuid-avery:mrec-1", "kind": "video"}}, "transcript_ref": "meeting-transcript:mtg-uuid-avery", "summary_ref": "meeting-summary:mtg-uuid-avery"})
		}
	}
	if !reflect.DeepEqual(data, expected) {
		t.Fatalf("contract fields for %s\ngot:  %#v\nwant: %#v", event, data, expected)
	}
	for k, v := range data {
		if strings.HasSuffix(k, "_ref") {
			if ref, ok := v.(string); ok && strings.HasPrefix(ref, "http") {
				t.Fatalf("URL in %s", k)
			}
		}
	}
}
