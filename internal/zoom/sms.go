package zoom

import (
	"bytes"
	"encoding/json"
	"strings"
	"time"
)

// SMSContract is the texting contract this module provides (PRD section 9).
const SMSContract = "sms.provider.v1"

// SMS event types this module emits on sms.provider.v1.
const (
	SMSEventReceived = "message.received"
	SMSEventStatus   = "message.status"
)

// SMSRefusedEvent is the module's own inbox row for a send Zoom refused when it
// was asked. It never comes from Zoom, and the webhook never stores it: a forged
// copy fails the signature check and is refused like every SMS event.
const SMSRefusedEvent = "phone.sms_send_refused"

// SMSAttachmentRefPrefix starts every media_ref this module hands to texting.
const SMSAttachmentRefPrefix = "sms-attachment:"

// SMSScopes are the Zoom admin scopes the texting calls need, listed on the setup
// tab beside the call scopes (AdminScopes).
var SMSScopes = []string{
	"phone:read:list_numbers:admin", // GET /phone/numbers for the SMS-enabled numbers.
	"phone:write:sms_message:admin", // POST /phone/sms/messages to send a text.
	"phone:read:sms_message:admin",  // Download an inbound text's attachment by its id.
}

// SMSEventScopes are the read scopes Zoom's SMS webhook subscriptions need.
var SMSEventScopes = []string{
	"phone:read:sms_message:admin", // phone.sms_received, phone.sms_sent and phone.sms_sent_failed.
}

// SMSWebhookEvents are the Zoom SMS events to subscribe on the same app.
var SMSWebhookEvents = []string{
	"phone.sms_received",
	"phone.sms_sent",
	"phone.sms_sent_failed",
}

// IsSMSEvent reports whether a webhook or inbox event name is a texting event.
func IsSMSEvent(event string) bool {
	return strings.HasPrefix(event, "phone.sms_")
}

// SMSAttachmentURLs extracts each inbound attachment's Zoom download address for
// module-private storage under its media_ref. The address never crosses a contract.
func SMSAttachmentURLs(event string, full map[string]any) map[string]string {
	out := map[string]string{}
	if event != "phone.sms_received" {
		return out
	}
	for _, a := range smsAttachments(payloadObject(full)) {
		id := firstString(a, "id", "file_id")
		u := firstString(a, "download_url", "file_url")
		if id != "" && u != "" {
			out[SMSAttachmentRefPrefix+id] = u
		}
	}
	return out
}

// smsAttachmentAddressKeys are the keys on a texting attachment whose value opens
// the file at Zoom.
var smsAttachmentAddressKeys = []string{"download_url", "file_url"}

// StripSMSAttachmentURLs takes Zoom's attachment addresses (download_url and
// file_url) out of a texting webhook before the module keeps it in its inbox.
// It returns the body to store and, for phone.sms_received, each attachment's
// address under its media_ref, which the caller keeps in artifact_locations: the
// one copy the media operation reads. A body with no address comes back as it
// was. Numbers keep their exact digits.
func StripSMSAttachmentURLs(event string, raw []byte) ([]byte, map[string]string, error) {
	var full map[string]any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&full); err != nil {
		return nil, nil, err
	}
	locations := SMSAttachmentURLs(event, full)
	stripped := false
	for _, a := range smsAttachments(payloadObject(full)) {
		for _, k := range smsAttachmentAddressKeys {
			if _, ok := a[k]; ok {
				delete(a, k)
				stripped = true
			}
		}
	}
	if !stripped {
		return raw, locations, nil
	}
	out, err := json.Marshal(full)
	if err != nil {
		return nil, nil, err
	}
	return out, locations, nil
}

// SMSAttachmentRefs lists the media_ref of each attachment on an inbound text,
// with or without its address, so a purge finds the artifact_locations rows of a
// stored webhook whose addresses were taken out.
func SMSAttachmentRefs(event string, full map[string]any) []string {
	refs := []string{}
	if event != "phone.sms_received" {
		return refs
	}
	for _, a := range smsAttachments(payloadObject(full)) {
		if id := firstString(a, "id", "file_id"); id != "" {
			refs = append(refs, SMSAttachmentRefPrefix+id)
		}
	}
	return refs
}

// MapSMSEvents turns a Zoom SMS webhook (or the module's own refusal row) into
// sms.provider.v1 events. Key is the stable identity of the event, so the same
// message delivered twice by Zoom makes one contract event.
func MapSMSEvents(event string, full map[string]any) []ContractEvent {
	return MapSMSEventsFor(event, full, nil)
}

// GroupText reports an inbound text with more than one recipient, where the
// firm's number has to be picked out from the others.
func GroupText(event string, full map[string]any) bool {
	if event != "phone.sms_received" {
		return false
	}
	members, _ := payloadObject(full)["to_members"].([]any)
	return len(members) > one
}

// MapSMSEventsFor is MapSMSEvents with isFirm naming the firm's SMS-enabled
// numbers, so a group text's provider_number_id is the firm's number and not
// whichever recipient Zoom listed first. isFirm may be nil.
func MapSMSEventsFor(event string, full map[string]any, isFirm func(string) bool) []ContractEvent {
	obj := payloadObject(full)
	switch event {
	case "phone.sms_received":
		id := asString(obj["message_id"])
		if id == "" {
			return nil
		}
		sender, _ := obj["sender"].(map[string]any)
		refs := []string{}
		for _, a := range smsAttachments(obj) {
			if aid := firstString(a, "id", "file_id"); aid != "" {
				refs = append(refs, SMSAttachmentRefPrefix+aid)
			}
		}
		to := firmNumber(obj, isFirm)
		return []ContractEvent{{Type: SMSEventReceived, Key: "received:" + id, Data: map[string]any{
			"provider":            ProviderID,
			"provider_message_id": id,
			"provider_number_id":  to,
			"from_e164":           strings.TrimSpace(asString(sender["phone_number"])),
			"to_e164":             to,
			"body":                asString(obj["message"]),
			"media_refs":          refs,
			"received_at":         receivedAt(obj, full),
		}}}
	case "phone.sms_sent":
		id := asString(obj["message_id"])
		if id == "" {
			return nil
		}
		// Zoom sends no carrier receipt. phone.sms_sent is its last word that the
		// message left Zoom, so it reads as delivered (PRD 9.3, MOD-ZSM-03) unless
		// the event names a status of its own.
		status := mapSMSStatus(firstString(obj, "delivery_status", "message_status", "status"))
		if status == "" {
			status = "delivered"
		}
		code, text := nullString(""), nullString("")
		if status == "failed" || status == "undelivered" {
			code, text = smsError(obj)
		}
		return []ContractEvent{statusEvent(id, status, receivedAt(obj, full), code, text)}
	case "phone.sms_sent_failed":
		id := asString(obj["message_id"])
		if id == "" {
			return nil
		}
		code, text := smsError(obj)
		return []ContractEvent{statusEvent(id, "failed", receivedAt(obj, full), code, text)}
	case SMSRefusedEvent:
		id := asString(obj["provider_message_id"])
		if id == "" {
			return nil
		}
		// Zoom gives no time for a refusal it answered at once; the module fills in
		// when it received the answer.
		return []ContractEvent{statusEvent(id, "failed", "", nullString(asString(obj["error_code"])), nullString(asString(obj["error_text"])))}
	}
	return nil
}

// statusEvent is message.status. statusAt is Zoom's time for the status, or ""
// when Zoom gives none and the module fills in the webhook's receive time.
func statusEvent(id, status, statusAt string, code, text any) ContractEvent {
	return ContractEvent{Type: SMSEventStatus, Key: "status:" + id + ":" + status, Data: map[string]any{
		"provider_message_id": id,
		"status":              status,
		"status_at":           statusAt,
		"error_code":          code,
		"error_text":          text,
		// Zoom reports no per-message cost.
		"cost":     nil,
		"currency": nil,
	}}
}

// mapSMSStatus reads an explicit Zoom status word onto the contract's statuses.
func mapSMSStatus(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	switch {
	case s == "":
		return ""
	case strings.Contains(s, "undeliver"):
		return "undelivered"
	case strings.Contains(s, "deliver"):
		return "delivered"
	case strings.Contains(s, "fail") || strings.Contains(s, "reject") || strings.Contains(s, "refus"):
		return "failed"
	case strings.Contains(s, "queue") || strings.Contains(s, "pending") || strings.Contains(s, "sending"):
		return "queued"
	case strings.Contains(s, "sent"):
		return "sent"
	default:
		return ""
	}
}

// smsError reads Zoom's failure code and words from a failed SMS event.
func smsError(obj map[string]any) (any, any) {
	code := firstString(obj, "error_code", "failure_code", "code")
	text := firstString(obj, "error_message", "failure_reason", "reason")
	return nullString(code), nullString(text)
}

func smsAttachments(obj map[string]any) []map[string]any {
	raw, _ := obj["attachments"].([]any)
	out := make([]map[string]any, zero, len(raw))
	for _, item := range raw {
		if a, ok := item.(map[string]any); ok {
			out = append(out, a)
		}
	}
	return out
}

// firmNumber is the firm's number an inbound text went to. In a group text the
// first recipient may be another outside number, so it takes, in order: the
// recipient that is one of the firm's SMS-enabled numbers, the recipient that is
// the session's owner, the first recipient with a number, then the owner's number.
func firmNumber(obj map[string]any, isFirm func(string) bool) string {
	owner, _ := obj["owner"].(map[string]any)
	ownerID := strings.TrimSpace(asString(owner["id"]))
	members, _ := obj["to_members"].([]any)
	var numbers, ids []string
	for _, raw := range members {
		if m, ok := raw.(map[string]any); ok {
			if n := strings.TrimSpace(asString(m["phone_number"])); n != "" {
				numbers = append(numbers, n)
				ids = append(ids, strings.TrimSpace(asString(m["id"])))
			}
		}
	}
	if isFirm != nil {
		for _, n := range numbers {
			if isFirm(n) {
				return n
			}
		}
	}
	if ownerID != "" {
		for i, id := range ids {
			if id == ownerID {
				return numbers[i]
			}
		}
	}
	if len(numbers) > zero {
		return numbers[zero]
	}
	return strings.TrimSpace(firstString(owner, "phone_number", "sms_number"))
}

// receivedAt is Zoom's own time for a text event: date_time passed through, or
// with none, event_ts. It is "" when Zoom gives neither.
func receivedAt(obj, full map[string]any) string {
	if at := asString(obj["date_time"]); at != "" {
		return at
	}
	if at, err := timestampTime(asString(full["event_ts"])); err == nil && at.Unix() > int64(zero) {
		return at.UTC().Format(time.RFC3339Nano)
	}
	return ""
}
