package zoom

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
)

// ProviderID is the module id stamped on every contract event.
const ProviderID = "phone-zoom"

// ContractEvent is one phone/meetings contract event produced from a Zoom webhook.
type ContractEvent struct {
	Type string
	Data map[string]any
	// Key, when set, is the event's stable identity: the processor derives the
	// contract event id from it, so a repeat of the same Zoom message makes one event.
	Key string
}

// RecordingRef is one entry in meeting.recording.ready recording_refs.
type RecordingRef struct {
	Ref  string `json:"ref"`
	Kind string `json:"kind"`
}

// MapResult maps Zoom's human-readable call result to the contract result enum.
func MapResult(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	if s == "" {
		return "other"
	}
	switch {
	case strings.Contains(s, "voicemail"):
		return "voicemail"
	case strings.Contains(s, "connect"):
		return "connected"
	case strings.Contains(s, "no answer") || strings.Contains(s, "no_answer") ||
		strings.Contains(s, "ring") || strings.Contains(s, "timeout"):
		return "no_answer"
	case strings.Contains(s, "miss") || strings.Contains(s, "cancel") || strings.Contains(s, "abandon"):
		return "missed"
	case strings.Contains(s, "busy"):
		return "busy"
	case strings.Contains(s, "declin") || strings.Contains(s, "reject"):
		return "declined"
	case strings.Contains(s, "fail"):
		return "failed"
	default:
		return "other"
	}
}

// MapEvents turns a Zoom webhook event name + full payload into contract events.
// fullPayload is the stored Zoom shape: { event, payload: { object, account_id }, event_ts }.
func MapEvents(event string, fullPayload map[string]any) []ContractEvent {
	obj := payloadObject(fullPayload)
	base := func() map[string]any {
		return map[string]any{
			"provider":     ProviderID,
			"source_event": event,
		}
	}

	switch event {
	case "phone.callee_call_log_completed", "phone.caller_call_log_completed":
		firmUserID := asString(obj["user_id"])
		logs, _ := obj["call_logs"].([]any)
		out := make([]ContractEvent, zero, len(logs))
		for _, raw := range logs {
			entry, _ := raw.(map[string]any)
			if entry == nil {
				continue
			}
			direction := asString(entry["direction"])
			if direction != "inbound" && direction != "outbound" && direction != "internal" {
				direction = "inbound"
			}
			outbound := direction == "outbound"
			numberKey, nameKey := "caller_number", "caller_name"
			if outbound {
				numberKey, nameKey = "callee_number", "callee_name"
			}
			data := base()
			data["provider_call_id"] = asString(entry["call_id"])
			data["provider_call_log_id"] = nullIfEmpty(firstString(entry, "id", "call_log_id"))
			data["provider_user_id"] = firmUserID
			data["direction"] = direction
			data["result"] = MapResult(asString(entry["result"]))
			data["external_number_raw"] = nullString(asString(entry[numberKey]))
			data["external_name"] = nullIfEmpty(asString(entry[nameKey]))
			data["started_at"] = nullString(asString(entry["date_time"]))
			data["ended_at"] = nullString(asString(entry["call_end_time"]))
			data["duration_seconds"] = asInt(entry["duration"])
			data["has_voicemail"] = entry["has_voicemail"] == true
			data["backfilled"] = false
			out = append(out, ContractEvent{Type: "call.completed", Data: data})
		}
		return out

	case "phone.voicemail_received":
		data := base()
		data["provider_call_id"] = asString(obj["call_id"])
		data["provider_call_log_id"] = nullIfEmpty(asString(obj["call_log_id"]))
		userID := asString(obj["callee_user_id"])
		if userID == "" {
			if owner, ok := obj["owner"].(map[string]any); ok {
				userID = asString(owner["id"])
			}
		}
		data["provider_user_id"] = userID
		data["external_number_raw"] = nullString(asString(obj["caller_number"]))
		data["external_name"] = nullIfEmpty(asString(obj["caller_name"]))
		data["occurred_at"] = nullString(asString(obj["date_time"]))
		data["duration_seconds"] = asInt(obj["duration"])
		data["audio_ref"] = nil
		vmID := firstString(obj, "id", "voicemail_id")
		if vmID == "" {
			data["transcript_ref"] = nil
		} else {
			data["transcript_ref"] = "voicemail:" + vmID
			data["audio_ref"] = "voicemail:" + vmID
		}
		return []ContractEvent{{Type: "voicemail.ready", Data: data}}

	case "phone.recording_completed":
		recs, ok := obj["recordings"].([]any)
		if !ok {
			recs = []any{obj}
		}
		out := make([]ContractEvent, zero, len(recs))
		for _, raw := range recs {
			rec, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			id := firstString(rec, "id", "recording_id")
			callID := firstString(rec, "call_id")
			if callID == "" {
				callID = asString(obj["call_id"])
			}
			data := base()
			data["provider_call_id"] = callID
			data["recording_id"] = nullIfEmpty(id)
			data["audio_ref"], data["transcript_ref"] = nil, nil
			if id != "" {
				data["audio_ref"], data["transcript_ref"] = "recording:"+id, "recording:"+id
			}
			out = append(out, ContractEvent{Type: "recording.ready", Data: data})
		}
		return out

	case "meeting.started", "meeting.ended":
		data := base()
		mergeMeetingInstance(data, obj, event == "meeting.ended")
		return []ContractEvent{{Type: event, Data: data}}

	case "meeting.participant_joined", "meeting.participant_left":
		data := base()
		mergeMeetingInstance(data, obj, false)
		p, _ := obj["participant"].(map[string]any)
		if p == nil {
			p = map[string]any{}
		}
		action := "joined"
		if event == "meeting.participant_left" {
			action = "left"
		}
		data["action"] = action
		data["participant_id"] = nullIfEmpty(firstString(p, "participant_uuid", "id", "user_id"))
		email := asString(p["email"])
		if email == "" {
			data["email"] = nil
		} else {
			data["email"] = email
		}
		data["display_name"] = nullIfEmpty(asString(p["user_name"]))
		data["join_time"] = nullString(asString(p["join_time"]))
		data["leave_time"] = nullString(asString(p["leave_time"]))
		data["provider_user_id"] = asString(p["user_id"])
		return []ContractEvent{{Type: "meeting.participant", Data: data}}

	case "recording.completed":
		data := base()
		mergeMeetingInstance(data, obj, false)
		uuid := asString(obj["uuid"])
		data["recording_refs"] = recordingRefsFrom(obj)
		if uuid == "" {
			data["transcript_ref"] = nil
			data["summary_ref"] = nil
		} else {
			data["transcript_ref"] = "meeting-transcript:" + uuid
			data["summary_ref"] = "meeting-summary:" + uuid
		}
		return []ContractEvent{{Type: "meeting.recording.ready", Data: data}}

	default:
		return nil
	}
}

func payloadObject(full map[string]any) map[string]any {
	if full == nil {
		return map[string]any{}
	}
	payload, _ := full["payload"].(map[string]any)
	if payload == nil {
		return map[string]any{}
	}
	obj, _ := payload["object"].(map[string]any)
	if obj == nil {
		return map[string]any{}
	}
	return obj
}

func mergeMeetingInstance(data map[string]any, obj map[string]any, ended bool) {
	if obj["id"] == nil {
		data["provider_meeting_id"] = nil
	} else {
		data["provider_meeting_id"] = fmt.Sprint(obj["id"])
		// float64 from JSON may print as 8.123e+10; prefer integer form when whole.
		if f, ok := obj["id"].(float64); ok {
			data["provider_meeting_id"] = strconv.FormatInt(int64(f), ten)
		}
	}
	data["provider_meeting_instance_id"] = asString(obj["uuid"])
	data["host_provider_user_id"] = asString(obj["host_id"])
	data["topic"] = nullString(asString(obj["topic"]))

	data["meeting_type"] = mapMeetingType(obj["type"])
	data["scheduled_start_at"] = nullString(asString(obj["start_time"]))
	if ended {
		data["actual_start_at"] = nullString(asString(obj["start_time"]))
		data["actual_end_at"] = nullString(asString(obj["end_time"]))
		if obj["duration"] == nil {
			data["duration_minutes"] = nil
		} else {
			data["duration_minutes"] = asInt(obj["duration"])
		}
	} else {
		data["actual_start_at"] = nullString(asString(obj["start_time"]))
		data["actual_end_at"] = nil
		data["duration_minutes"] = nil
	}
}

func mapMeetingType(t any) any {
	if t == nil {
		return nil
	}
	n := asInt(t)
	switch n {
	case meetingTypeInstant:
		return "instant"
	case meetingTypeScheduled:
		return "scheduled"
	case meetingTypeRecurringA, meetingTypeRecurringB:
		return "recurring"
	default:
		return "other"
	}
}

func recordingRefsFrom(obj map[string]any) []map[string]any {
	files, _ := obj["recording_files"].([]any)
	out := make([]map[string]any, zero, len(files))
	for _, raw := range files {
		f, _ := raw.(map[string]any)
		if f == nil {
			continue
		}
		id := firstString(f, "id")
		uuid := asString(obj["uuid"])
		if id == "" || uuid == "" {
			continue
		}
		kind := "video"
		ft := strings.ToUpper(asString(f["file_type"]))
		switch {
		case strings.Contains(ft, "AUDIO"):
			kind = "audio"
		case strings.Contains(ft, "CHAT"):
			kind = "chat"
		case strings.Contains(ft, "TRANSCRIPT"):
			continue
		}
		out = append(out, map[string]any{"ref": "mtg-rec:" + uuid + ":" + id, "kind": kind})
	}
	return out
}

func asString(v any) string {
	if v == nil {
		return ""
	}
	switch x := v.(type) {
	case string:
		return x
	case float64:
		return strconv.FormatInt(int64(x), ten)
	case int:
		return strconv.Itoa(x)
	case int64:
		return strconv.FormatInt(x, ten)
	default:
		return fmt.Sprint(v)
	}
}

func asInt(v any) int {
	switch x := v.(type) {
	case int:
		return x
	case int64:
		return int(x)
	case json.Number:
		n, _ := x.Int64()
		return int(n)
	case float64:
		return int(x)
	case string:
		n, _ := strconv.Atoi(x)
		return n
	default:
		return zero
	}
}

func firstString(m map[string]any, keys ...string) string {
	for _, k := range keys {
		if s := asString(m[k]); s != "" {
			return s
		}
	}
	return ""
}

func nullIfEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func nullString(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// ArtifactURLs extracts provider download locations for module-private storage only.
func ArtifactURLs(event string, full map[string]any) map[string]string {
	obj := payloadObject(full)
	out := map[string]string{}
	put := func(ref string, o map[string]any) {
		if u := firstString(o, "download_url", "file_url"); u != "" {
			out[ref] = u
		}
	}
	switch event {
	case "phone.voicemail_received":
		if id := firstString(obj, "id", "voicemail_id"); id != "" {
			put("voicemail:"+id, obj)
		}
	case "phone.recording_completed":
		recs, ok := obj["recordings"].([]any)
		if !ok {
			recs = []any{obj}
		}
		for _, raw := range recs {
			if rec, ok := raw.(map[string]any); ok {
				if id := firstString(rec, "id", "recording_id"); id != "" {
					put("recording:"+id, rec)
				}
			}
		}
	case "recording.completed":
		recs, _ := obj["recording_files"].([]any)
		for _, raw := range recs {
			if rec, ok := raw.(map[string]any); ok {
				if id, uuid := firstString(rec, "id"), asString(obj["uuid"]); id != "" && uuid != "" {
					put("mtg-rec:"+uuid+":"+id, rec)
				}
			}
		}
	}
	return out
}

// CallHistoryEvent maps one GET /phone/call_history row to call.completed data,
// as Unified's backfill does (live-verified): call_history names its fields
// caller_did_number, callee_did_number, call_result, start_time, end_time and
// caller_user_id/callee_user_id. The webhook spellings (caller_number, result,
// date_time, call_end_time, user_id) are accepted as fallbacks. A row with no
// call_id is skipped, because call_id is the upsert key.
func CallHistoryEvent(row map[string]any) (map[string]any, bool) {
	callID := asString(row["call_id"])
	if callID == "" {
		return nil, false
	}
	direction := asString(row["direction"])
	if direction != "inbound" && direction != "outbound" && direction != "internal" {
		direction = "inbound"
	}
	outbound := direction == "outbound"
	number := firstString(row, "caller_did_number", "caller_number")
	name := asString(row["caller_name"])
	userID := firstString(row, "callee_user_id", "user_id")
	if outbound {
		number = firstString(row, "callee_did_number", "callee_number")
		name = asString(row["callee_name"])
		userID = firstString(row, "caller_user_id", "user_id")
	}
	return map[string]any{
		"provider":             ProviderID,
		"source_event":         "backfill",
		"provider_call_id":     callID,
		"provider_call_log_id": nullIfEmpty(firstString(row, "id", "call_log_id")),
		"provider_user_id":     userID,
		"direction":            direction,
		"result":               MapResult(firstString(row, "call_result", "result")),
		"external_number_raw":  nullString(number),
		"external_name":        nullIfEmpty(name),
		"started_at":           nullString(firstString(row, "start_time", "date_time")),
		"ended_at":             nullString(firstString(row, "end_time", "call_end_time")),
		"duration_seconds":     asInt(row["duration"]),
		"has_voicemail":        row["has_voicemail"] == true,
		"backfilled":           true,
	}, true
}
