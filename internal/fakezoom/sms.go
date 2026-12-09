package fakezoom

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"github.com/google/uuid"
)

// Zoom Phone SMS, built from Zoom's Phone API reference: GET /phone/numbers lists
// the account's numbers with their capability and assignee, POST
// /phone/sms/messages sends a text as a sender (user and phone number) to
// to_members, with attachments as base64_encoding and type, and answers
// message_id and session_id. Inbound attachments download from the
// download_url the phone.sms_received webhook carries, with the app's token.

// Assignee is who a Zoom Phone number belongs to: a user, a call queue or a
// shared line group.
type Assignee struct {
	ID   string `json:"id"`
	Name string `json:"name,omitempty"`
	Type string `json:"type"`
}

// PhoneNumber is one row of GET /phone/numbers.
type PhoneNumber struct {
	ID          string    `json:"id"`
	Number      string    `json:"number"`
	DisplayName string    `json:"display_name,omitempty"`
	Status      string    `json:"status,omitempty"`
	NumberType  string    `json:"number_type,omitempty"`
	Capability  []string  `json:"capability,omitempty"`
	Assignee    *Assignee `json:"assignee,omitempty"`
}

// SMSAttachment is one attachment of a sent text, decoded.
type SMSAttachment struct {
	Type  string
	Bytes []byte
}

// SentSMS is one text the fake accepted.
type SentSMS struct {
	MessageID    string
	SessionID    string
	SenderUserID string
	SenderNumber string
	To           []string
	Message      string
	Attachments  []SMSAttachment
}

type smsRefusal struct {
	status  int
	code    int
	message string
}

// SetPhoneNumber adds or replaces a phone number row.
func (s *Server) SetPhoneNumber(n PhoneNumber) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if n.Status == "" {
		n.Status = "normal"
	}
	if n.NumberType == "" {
		n.NumberType = "toll"
	}
	for i, have := range s.phoneNumbers {
		if have.ID == n.ID {
			s.phoneNumbers[i] = n
			return
		}
	}
	s.phoneNumbers = append(s.phoneNumbers, n)
}

// SetPhoneNumbersPageSize forces paging of GET /phone/numbers.
func (s *Server) SetPhoneNumbersPageSize(size int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.phoneNumbersPageSize = size
}

// RefuseSMS makes POST /phone/sms/messages from number answer the HTTP status
// with Zoom's {code, message}, as Zoom does when the number's business texting
// (10DLC) registration isn't approved.
func (s *Server) RefuseSMS(number string, status, code int, message string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if status == zero {
		delete(s.smsRefusals, number)
		return
	}
	s.smsRefusals[number] = smsRefusal{status: status, code: code, message: message}
}

// SentSMS returns a copy of the texts the fake accepted, oldest first.
func (s *Server) SentSMS() []SentSMS {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]SentSMS(nil), s.sentSMS...)
}

// SMSSendAttempts counts every POST /phone/sms/messages, refused ones included.
func (s *Server) SMSSendAttempts() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.smsAttempts
}

// SetSMSAttachment serves an inbound attachment's bytes at the address
// SMSAttachmentURL returns.
func (s *Server) SetSMSAttachment(id, contentType string, body []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	key := "/download/sms/" + id
	s.audio[key] = body
	s.contentTypes[key] = contentType
}

// RemoveSMSAttachment makes the attachment's address answer 404.
func (s *Server) RemoveSMSAttachment(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.audio, "/download/sms/"+id)
}

// SMSAttachmentURL is the download_url a phone.sms_received webhook carries.
func (s *Server) SMSAttachmentURL(id string) string {
	return s.URL + "/v2/download/sms/" + url.PathEscape(id)
}

var e164Pattern = regexp.MustCompile(`^\+[1-9][0-9]{6,14}$`)

// zoomSMSTypes are the attachment types Zoom's send API takes.
var zoomSMSTypes = map[string]bool{"PNG": true, "GIF": true, "JPG": true, "AUDIO": true, "VIDEO": true, "OTHER": true}

func (s *Server) handlePhoneNumbers(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	rows := append([]PhoneNumber(nil), s.phoneNumbers...)
	forced := s.phoneNumbersPageSize
	s.mu.Unlock()
	if t := r.URL.Query().Get("type"); t == "assigned" {
		kept := rows[:zero]
		for _, n := range rows {
			if n.Assignee != nil {
				kept = append(kept, n)
			}
		}
		rows = kept
	}
	start, _ := strconv.Atoi(r.URL.Query().Get("next_page_token"))
	size, _ := strconv.Atoi(r.URL.Query().Get("page_size"))
	if forced > zero {
		size = forced
	}
	if size <= zero || size > hundred {
		size = hundred
	}
	if start < zero || start > len(rows) {
		writeJSON(w, httpBadRequest, map[string]any{"code": zoomInvalidParameter, "message": "Invalid next page token."})
		return
	}
	end := min(start+size, len(rows))
	next := ""
	if end < len(rows) {
		next = strconv.Itoa(end)
	}
	writeJSON(w, httpOK, map[string]any{"phone_numbers": rows[start:end], "page_size": size, "next_page_token": next, "total_records": len(rows)})
}

func (s *Server) handleSendSMS(w http.ResponseWriter, body []byte) {
	var in struct {
		Message     string `json:"message"`
		SessionID   string `json:"session_id"`
		Attachments []struct {
			Base64 string `json:"base64_encoding"`
			Type   string `json:"type"`
		} `json:"attachments"`
		Sender struct {
			UserID      string `json:"user_id"`
			PhoneNumber string `json:"phone_number"`
		} `json:"sender"`
		ToMembers []struct {
			PhoneNumber string `json:"phone_number"`
		} `json:"to_members"`
	}
	s.mu.Lock()
	s.smsAttempts++
	s.mu.Unlock()
	if err := json.Unmarshal(body, &in); err != nil {
		writeJSON(w, httpBadRequest, map[string]any{"code": zoomInvalidParameter, "message": "Invalid request body."})
		return
	}
	s.mu.Lock()
	var number *PhoneNumber
	for i := range s.phoneNumbers {
		if s.phoneNumbers[i].Number == in.Sender.PhoneNumber {
			n := s.phoneNumbers[i]
			number = &n
		}
	}
	refusal, refused := s.smsRefusals[in.Sender.PhoneNumber]
	s.mu.Unlock()
	switch {
	case number == nil || !hasSMS(number.Capability):
		writeJSON(w, httpBadRequest, map[string]any{"code": zoomInvalidParameter, "message": "The sender phone number can't send SMS."})
		return
	case number.Assignee == nil || in.Sender.UserID != number.Assignee.ID:
		writeJSON(w, httpBadRequest, map[string]any{"code": zoomInvalidParameter, "message": "The sender doesn't own this phone number."})
		return
	case len(in.ToMembers) == zero:
		writeJSON(w, httpBadRequest, map[string]any{"code": zoomInvalidParameter, "message": "to_members is required."})
		return
	case strings.TrimSpace(in.Message) == "" && len(in.Attachments) == zero:
		writeJSON(w, httpBadRequest, map[string]any{"code": zoomInvalidParameter, "message": "message or attachments is required."})
		return
	}
	var to []string
	for _, m := range in.ToMembers {
		if !e164Pattern.MatchString(m.PhoneNumber) {
			writeJSON(w, httpBadRequest, map[string]any{"code": zoomInvalidParameter, "message": "Invalid to_members phone number."})
			return
		}
		to = append(to, m.PhoneNumber)
	}
	var atts []SMSAttachment
	for _, a := range in.Attachments {
		raw, err := base64.StdEncoding.DecodeString(a.Base64)
		if err != nil || !zoomSMSTypes[a.Type] {
			writeJSON(w, httpBadRequest, map[string]any{"code": zoomInvalidParameter, "message": "Invalid attachment."})
			return
		}
		atts = append(atts, SMSAttachment{Type: a.Type, Bytes: raw})
	}
	if refused {
		s.writeSMSAnswer(w, refusal.status, map[string]any{"code": refusal.code, "message": refusal.message})
		return
	}
	sent := SentSMS{
		MessageID:    uuid.NewString(),
		SessionID:    in.SessionID,
		SenderUserID: in.Sender.UserID,
		SenderNumber: in.Sender.PhoneNumber,
		To:           to,
		Message:      in.Message,
		Attachments:  atts,
	}
	if sent.SessionID == "" {
		sent.SessionID = uuid.NewString()
	}
	s.mu.Lock()
	s.sentSMS = append(s.sentSMS, sent)
	s.mu.Unlock()
	s.writeSMSAnswer(w, httpCreated, map[string]any{"message_id": sent.MessageID, "session_id": sent.SessionID})
}

// writeSMSAnswer answers a send the module reached Zoom with, as Zoom does, with
// its x-zm-trackingid header, and keeps the exact body for SMSSendAnswers.
func (s *Server) writeSMSAnswer(w http.ResponseWriter, status int, v any) {
	body, _ := json.Marshal(v)
	s.mu.Lock()
	s.smsAnswers = append(s.smsAnswers, body)
	s.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("x-zm-trackingid", "v=2.0;clid=us06;rid=WEB_"+strings.ReplaceAll(uuid.NewString(), "-", ""))
	w.WriteHeader(status)
	_, _ = w.Write(body)
}

// SMSSendAnswers returns the exact bodies the fake answered the module's text
// sends with (accepted or refused), in order.
func (s *Server) SMSSendAnswers() [][]byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([][]byte, zero, len(s.smsAnswers))
	for _, a := range s.smsAnswers {
		out = append(out, append([]byte(nil), a...))
	}
	return out
}

func hasSMS(capability []string) bool {
	for _, c := range capability {
		if strings.EqualFold(c, "sms") {
			return true
		}
	}
	return false
}
