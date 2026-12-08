package zoom

import (
	"testing"
)

func wrap(event string, object map[string]any) map[string]any {
	return map[string]any{
		"event": event,
		"payload": map[string]any{
			"account_id": "acct-test",
			"object":     object,
		},
		"event_ts": int64(1788271200000),
	}
}

func TestMapResult(t *testing.T) {
	cases := []struct {
		in, want string
	}{
		{"", "other"},
		{"Voicemail left", "voicemail"},
		{"Call connected", "connected"},
		{"No Answer", "no_answer"},
		{"no_answer", "no_answer"},
		{"Still ringing", "no_answer"},
		{"timeout", "no_answer"},
		{"Missed call", "missed"},
		{"Caller canceled", "missed"},
		{"abandoned", "missed"},
		{"Line busy", "busy"},
		{"Declined", "declined"},
		{"rejected", "declined"},
		{"Call failed", "failed"},
		{"weird status", "other"},
	}
	for _, c := range cases {
		if got := MapResult(c.in); got != c.want {
			t.Errorf("MapResult(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestMapCalleeCallLogCompleted(t *testing.T) {
	ev := "phone.callee_call_log_completed"
	out := MapEvents(ev, wrap(ev, map[string]any{
		"user_id": "firm-user-jordan",
		"call_logs": []any{
			map[string]any{
				"id": "log-1", "call_id": "call-1", "direction": "inbound",
				"result": "No Answer", "caller_number": "+15555550101",
				"caller_name": "Avery Sample", "callee_number": "100",
				"date_time": "2026-09-01T14:00:00Z", "call_end_time": "2026-09-01T14:00:30Z",
				"duration": float64(30), "has_voicemail": false,
			},
			map[string]any{
				"call_log_id": "log-2", "call_id": "call-2", "direction": "weird",
				"result": "Call connected", "caller_number": "5555550102",
			},
		},
	}))
	if len(out) != two {
		t.Fatalf("len = %d, want 2", len(out))
	}
	if out[0].Type != "call.completed" {
		t.Fatalf("type = %q", out[0].Type)
	}
	d := out[0].Data
	if d["provider"] != ProviderID || d["source_event"] != ev {
		t.Fatalf("provider/source = %#v", d)
	}
	if d["provider_call_id"] != "call-1" || d["provider_call_log_id"] != "log-1" {
		t.Fatalf("ids = %#v", d)
	}
	if d["direction"] != "inbound" || d["result"] != "no_answer" {
		t.Fatalf("dir/result = %#v", d)
	}
	if d["external_number_raw"] != "+15555550101" || d["external_name"] != "Avery Sample" {
		t.Fatalf("external = %#v", d)
	}
	if d["duration_seconds"] != 30 || d["has_voicemail"] != false || d["backfilled"] != false {
		t.Fatalf("dur/vm/backfill = %#v", d)
	}
	if out[1].Data["provider_call_log_id"] != "log-2" {
		t.Fatalf("log-2 id = %#v", out[1].Data["provider_call_log_id"])
	}
	if out[1].Data["direction"] != "inbound" || out[1].Data["result"] != "connected" {
		t.Fatalf("second log = %#v", out[1].Data)
	}
	if out[1].Data["external_name"] != nil {
		t.Fatalf("empty name should be null, got %#v", out[1].Data["external_name"])
	}
}

func TestMapCallerCallLogOutbound(t *testing.T) {
	ev := "phone.caller_call_log_completed"
	out := MapEvents(ev, wrap(ev, map[string]any{
		"user_id": "firm-user-2",
		"call_logs": []any{
			map[string]any{
				"id": "log-3", "call_id": "call-3", "direction": "outbound",
				"result": "Call connected", "caller_number": "101",
				"callee_number": "+15555550103", "callee_name": "Riley Placeholder",
				"duration": float64(61), "has_voicemail": true,
			},
		},
	}))
	if len(out) != one {
		t.Fatalf("len = %d", len(out))
	}
	d := out[0].Data
	if d["direction"] != "outbound" || d["external_number_raw"] != "+15555550103" {
		t.Fatalf("%#v", d)
	}
	if d["external_name"] != "Riley Placeholder" || d["has_voicemail"] != true {
		t.Fatalf("%#v", d)
	}
	if d["duration_seconds"] != 61 {
		t.Fatalf("duration = %#v", d["duration_seconds"])
	}
}

func TestMapCallLogEmpty(t *testing.T) {
	ev := "phone.callee_call_log_completed"
	out := MapEvents(ev, wrap(ev, map[string]any{"user_id": "u"}))
	if len(out) != zero {
		t.Fatalf("want empty, got %d", len(out))
	}
}

func TestMapVoicemail(t *testing.T) {
	ev := "phone.voicemail_received"
	out := MapEvents(ev, wrap(ev, map[string]any{
		"id": "vm-1", "call_id": "call-4", "call_log_id": "log-4",
		"callee_user_id": "firm-user-1", "caller_number": "15555550104",
		"caller_name": "Avery Sample", "date_time": "2026-09-02T10:00:00Z",
		"duration": float64(12), "download_url": "https://example.test/vm-1",
	}))
	if len(out) != one || out[0].Type != "voicemail.ready" {
		t.Fatalf("%#v", out)
	}
	d := out[0].Data
	if d["provider_call_id"] != "call-4" || d["provider_call_log_id"] != "log-4" {
		t.Fatalf("%#v", d)
	}
	if d["provider_user_id"] != "firm-user-1" || d["occurred_at"] != "2026-09-02T10:00:00Z" {
		t.Fatalf("%#v", d)
	}
	if d["audio_ref"] != "voicemail:vm-1" {
		t.Fatalf("audio_ref = %#v", d["audio_ref"])
	}
	if d["transcript_ref"] != "voicemail:vm-1" {
		t.Fatalf("transcript_ref = %#v", d["transcript_ref"])
	}
}

func TestMapVoicemailOwnerFallback(t *testing.T) {
	out := MapEvents("phone.voicemail_received", wrap("phone.voicemail_received", map[string]any{
		"call_id": "call-5", "owner": map[string]any{"id": "owner-1"},
	}))
	d := out[0].Data
	if d["provider_user_id"] != "owner-1" {
		t.Fatalf("%#v", d)
	}
	if d["audio_ref"] != nil || d["transcript_ref"] != nil {
		t.Fatalf("want nil refs, got %#v", d)
	}
}

func TestMapPhoneRecording(t *testing.T) {
	ev := "phone.recording_completed"
	out := MapEvents(ev, wrap(ev, map[string]any{
		"recordings": []any{
			map[string]any{"id": "rec-1", "call_id": "call-6", "download_url": "https://example.test/rec-1"},
		},
	}))
	if out[0].Type != "recording.ready" {
		t.Fatalf("%#v", out[0])
	}
	d := out[0].Data
	if d["provider_call_id"] != "call-6" || d["recording_id"] != "rec-1" {
		t.Fatalf("%#v", d)
	}
	if d["audio_ref"] != "recording:rec-1" || d["transcript_ref"] != "recording:rec-1" {
		t.Fatalf("%#v", d)
	}
}

func TestMapPhoneRecordingFlat(t *testing.T) {
	out := MapEvents("phone.recording_completed", wrap("phone.recording_completed", map[string]any{
		"call_id": "call-7", "file_url": "https://example.test/rec-2",
	}))
	d := out[0].Data
	if d["recording_id"] != nil || d["transcript_ref"] != nil {
		t.Fatalf("%#v", d)
	}
	if d["audio_ref"] != nil {
		t.Fatalf("%#v", d["audio_ref"])
	}
}

func meetingObj() map[string]any {
	return map[string]any{
		"id": float64(81234567890), "uuid": "aB3/cd+EF==", "host_id": "host-user-1",
		"topic": "Sample v. Placeholder consult", "type": float64(2),
		"start_time": "2026-09-01T15:00:00Z", "end_time": "2026-09-01T15:45:00Z",
		"duration": float64(45),
	}
}

func TestMapMeetingStarted(t *testing.T) {
	out := MapEvents("meeting.started", wrap("meeting.started", meetingObj()))
	if len(out) != one || out[0].Type != "meeting.started" {
		t.Fatalf("%#v", out)
	}
	d := out[0].Data
	if d["provider_meeting_id"] != "81234567890" || d["provider_meeting_instance_id"] != "aB3/cd+EF==" {
		t.Fatalf("%#v", d)
	}
	if d["meeting_type"] != "scheduled" || d["actual_start_at"] != "2026-09-01T15:00:00Z" {
		t.Fatalf("%#v", d)
	}
	if d["actual_end_at"] != nil || d["duration_minutes"] != nil {
		t.Fatalf("%#v", d)
	}
	if d["provider"] != ProviderID || d["source_event"] != "meeting.started" {
		t.Fatalf("%#v", d)
	}
}

func TestMapMeetingEnded(t *testing.T) {
	obj := meetingObj()
	obj["type"] = float64(8)
	out := MapEvents("meeting.ended", wrap("meeting.ended", obj))
	d := out[0].Data
	if d["meeting_type"] != "recurring" || d["actual_start_at"] != "2026-09-01T15:00:00Z" {
		t.Fatalf("%#v", d)
	}
	if d["actual_end_at"] != "2026-09-01T15:45:00Z" || d["duration_minutes"] != 45 {
		t.Fatalf("%#v", d)
	}
}

func TestMapParticipantJoined(t *testing.T) {
	ev := "meeting.participant_joined"
	obj := meetingObj()
	obj["type"] = float64(1)
	obj["participant"] = map[string]any{
		"participant_uuid": "pu-1", "user_id": "host-user-1",
		"user_name": "Jordan Testwell", "email": "jordan@example.test",
		"join_time": "2026-09-01T15:01:00Z",
	}
	out := MapEvents(ev, wrap(ev, obj))
	if out[0].Type != "meeting.participant" {
		t.Fatalf("%#v", out[0])
	}
	d := out[0].Data
	if d["action"] != "joined" || d["meeting_type"] != "instant" {
		t.Fatalf("%#v", d)
	}
	if d["participant_id"] != "pu-1" || d["display_name"] != "Jordan Testwell" {
		t.Fatalf("%#v", d)
	}
	if d["leave_time"] != nil || d["provider_user_id"] != "host-user-1" {
		t.Fatalf("%#v", d)
	}
}

func TestMapParticipantLeft(t *testing.T) {
	ev := "meeting.participant_left"
	out := MapEvents(ev, wrap(ev, map[string]any{
		"uuid": "u-2",
		"participant": map[string]any{
			"id": "pid-2", "email": "", "leave_time": "2026-09-01T15:30:00Z",
		},
	}))
	d := out[0].Data
	if d["action"] != "left" || d["participant_id"] != "pid-2" {
		t.Fatalf("%#v", d)
	}
	if d["email"] != nil || d["provider_user_id"] != "" || d["provider_meeting_id"] != nil {
		t.Fatalf("%#v", d)
	}
}

func TestMapMeetingRecording(t *testing.T) {
	out := MapEvents("recording.completed", wrap("recording.completed", meetingObj()))
	if out[0].Type != "meeting.recording.ready" {
		t.Fatalf("%#v", out[0])
	}
	d := out[0].Data
	if d["transcript_ref"] != "meeting-transcript:aB3/cd+EF==" {
		t.Fatalf("transcript_ref = %#v", d["transcript_ref"])
	}
	if d["summary_ref"] != "meeting-summary:aB3/cd+EF==" {
		t.Fatalf("summary_ref = %#v", d["summary_ref"])
	}
	refs, ok := d["recording_refs"].([]map[string]any)
	if !ok || len(refs) != zero {
		// empty list is fine when no recording_files in payload
		if sl, ok2 := d["recording_refs"].([]any); !ok2 || len(sl) != zero {
			if refs == nil && !ok {
				// allow typed empty slice
				if sl2, ok3 := d["recording_refs"].([]RecordingRef); ok3 && len(sl2) == zero {
					return
				}
				t.Fatalf("recording_refs = %#v", d["recording_refs"])
			}
		}
	}
}

func TestMapUnmapped(t *testing.T) {
	for _, ev := range []string{"meeting.created", "recording.transcript_completed", "test"} {
		if out := MapEvents(ev, wrap(ev, meetingObj())); len(out) != zero {
			t.Fatalf("%s -> %d events", ev, len(out))
		}
	}
}

func TestCallHistoryEventLiveFieldsAndVariants(t *testing.T) {
	live, ok := CallHistoryEvent(map[string]any{
		"id": "log-1", "call_id": "call-1", "direction": "inbound", "call_result": "Call connected",
		"caller_did_number": "+15555550100", "caller_name": "Avery Sample", "callee_user_id": "zu_jordan_testwell",
		"start_time": "2026-06-01T14:00:00Z", "end_time": "2026-06-01T14:01:00Z", "duration": float64(60),
	})
	if !ok || live["external_number_raw"] != "+15555550100" || live["result"] != "connected" || live["provider_user_id"] != "zu_jordan_testwell" ||
		live["started_at"] != "2026-06-01T14:00:00Z" || live["ended_at"] != "2026-06-01T14:01:00Z" || live["duration_seconds"] != 60 ||
		live["backfilled"] != true || live["source_event"] != "backfill" || live["provider_call_log_id"] != "log-1" {
		t.Fatalf("live call_history row = %v", live)
	}
	webhook, ok := CallHistoryEvent(map[string]any{
		"call_id": "call-2", "direction": "outbound", "result": "Busy", "callee_number": "+15555550102",
		"callee_name": "Riley Placeholder", "user_id": "zu_jordan_testwell", "date_time": "2026-06-02T14:00:00Z",
	})
	if !ok || webhook["external_number_raw"] != "+15555550102" || webhook["result"] != "busy" || webhook["provider_user_id"] != "zu_jordan_testwell" ||
		webhook["started_at"] != "2026-06-02T14:00:00Z" || webhook["external_name"] != "Riley Placeholder" || webhook["provider_call_log_id"] != nil {
		t.Fatalf("webhook-spelled row = %v", webhook)
	}
	if _, ok := CallHistoryEvent(map[string]any{"id": "log-3"}); ok {
		t.Fatal("a row with no call_id was mapped")
	}
}
