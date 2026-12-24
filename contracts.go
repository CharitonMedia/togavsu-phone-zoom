package phonezoom

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"github.com/google/uuid"
	"net/http"
	"strings"
	"time"

	"github.com/CharitonMedia/togavsu-phone-zoom/internal/zoom"
	"github.com/CharitonMedia/togavsu/pkg/modulekit"
)

type contractEnvelope struct {
	RequestID string          `json:"request_id"`
	Input     json.RawMessage `json:"input"`
	// Sender is the consumer's module id from the verified v2 signature. Stored
	// answers are keyed to it, never to anything inside the body.
	Sender string `json:"-"`
}

// Contract headers the core's broker sets on every forwarded call.
const (
	contractHeader          = "X-Togavsu-Contract"
	contractOperationHeader = "X-Togavsu-Contract-Operation"
	contractConsumerHeader  = "X-Togavsu-Contract-Consumer"
	coreSenderID            = "core"
	contractPathPrefix      = "/contracts/"
)

// contractAreas maps the first path segment under /contracts/ to the contract the
// path serves, as package/togavsu-module.yaml declares it.
var contractAreas = map[string]string{
	"phone":    phoneContract,
	"meetings": meetingsContract,
	"sms":      zoom.SMSContract,
}

// pathContract reads the contract and operation a /contracts/{area}/{op} path serves.
func pathContract(path string) (string, string, bool) {
	area, op, ok := strings.Cut(strings.TrimPrefix(path, contractPathPrefix), "/")
	contract, known := contractAreas[area]
	if !ok || !known || op == "" || strings.Contains(op, "/") || !strings.HasPrefix(path, contractPathPrefix) {
		return "", "", false
	}
	return contract, op, true
}

// readContract checks a brokered call the way the contract rules require of every
// provider: both signatures through modulekit.VerifyWebhookSender, the sender equal
// to the consumer header, never the core, and the contract and operation headers
// equal to the path served. Any failure is 401 with no effect.
func (s *Server) readContract(w http.ResponseWriter, r *http.Request) (contractEnvelope, []byte, bool) {
	raw, err := readBounded(r.Body, int64(maxBodyBytes))
	if err != nil {
		writeJSON(w, httpOK, contractErr("invalid_input", "unreadable body"))
		return contractEnvelope{}, nil, false
	}
	sender, err := modulekit.VerifyWebhookSender(s.c.WebhookSecret, r.Header, raw, s.now(), webhookSkew)
	if err != nil {
		writeJSON(w, httpUnauthorized, map[string]string{"code": "bad_signature", "message": "the contract signature does not verify"})
		return contractEnvelope{}, nil, false
	}
	contract, op, known := pathContract(r.URL.Path)
	switch {
	case sender == coreSenderID,
		!singleHeader(r.Header, contractConsumerHeader, sender),
		!known,
		!singleHeader(r.Header, contractHeader, contract),
		!singleHeader(r.Header, contractOperationHeader, op):
		writeJSON(w, httpUnauthorized, map[string]string{"code": "bad_contract_headers", "message": "the contract headers don't match this call"})
		return contractEnvelope{}, nil, false
	}
	var env contractEnvelope
	if err := json.Unmarshal(raw, &env); err != nil {
		writeJSON(w, httpOK, contractErr("invalid_input", "the request is not readable"))
		return contractEnvelope{}, nil, false
	}
	env.Sender = sender
	return env, raw, true
}

// singleHeader reports whether h carries name exactly once, equal to want.
func singleHeader(h http.Header, name, want string) bool {
	v := h.Values(name)
	return len(v) == one && v[zero] == want && want != ""
}

func contractOK(result any) map[string]any {
	return map[string]any{"ok": true, "result": result}
}

func contractErr(code, message string) map[string]any {
	return map[string]any{"ok": false, "error": map[string]string{"code": code, "message": message}}
}

// operationError carries only shared contract codes and staff-safe messages.
type operationError struct{ Code, Message string }

func (e *operationError) Error() string { return e.Message }

func (s *Server) contractResult(result any, err error) map[string]any {
	if err == nil {
		return contractOK(result)
	}
	var ie *inputErr
	var oe *operationError
	var ze *zoomAPIError
	switch {
	case errors.As(err, &ie):
		return contractErr("invalid_input", ie.Error())
	case errors.As(err, &oe):
		return contractErr(oe.Code, oe.Message)
	case errors.As(err, &ze) && ze.Status == httpNotFound:
		return contractErr("not_found", "Zoom could not find this item.")
	default:
		s.c.Log.Printf("phone-zoom: operation failed: %v", err)
		return contractErr("unavailable", "Zoom is unavailable. Please try again.")
	}
}

// Only side effects are retained. A transaction claims the key before running;
// concurrent inserts wait for its result rather than repeating the side effect.
func (s *Server) withIdempotency(ctx context.Context, operation string, env contractEnvelope, run func() (any, error)) map[string]any {
	if operation != "meetings/create_meeting_link" && operation != "phone/backfill" && operation != "sms/send" {
		result, err := run()
		return s.contractResult(result, err)
	}
	if _, err := uuid.Parse(env.RequestID); err != nil {
		return contractErr("invalid_input", "request_id must be a UUID")
	}
	if env.Sender == "" {
		// readContract always sets the verified sender; never store an unkeyed answer.
		return contractErr("unavailable", "The contract call has no verified sender.")
	}
	if s.c.DB == nil {
		return contractErr("unavailable", "The module database is unavailable.")
	}
	if err := s.purgeContractAnswers(ctx); err != nil {
		return s.contractResult(nil, err)
	}
	tx, err := s.c.DB.BeginTx(ctx, nil)
	if err != nil {
		return s.contractResult(nil, err)
	}
	defer tx.Rollback()
	claim, err := tx.ExecContext(ctx, `INSERT INTO contract_answers(sender,request_id,operation,result,created_at) VALUES($1,$2,$3,NULL,$4) ON CONFLICT(sender,request_id) DO NOTHING`, env.Sender, env.RequestID, operation, s.now())
	if err != nil {
		return s.contractResult(nil, err)
	}
	n, err := claim.RowsAffected()
	if err != nil {
		return s.contractResult(nil, err)
	}
	if n == int64(zero) {
		var stored []byte
		var previous string
		if err := tx.QueryRowContext(ctx, `SELECT operation,result FROM contract_answers WHERE sender=$1 AND request_id=$2`, env.Sender, env.RequestID).Scan(&previous, &stored); err != nil {
			return s.contractResult(nil, err)
		}
		if previous != operation {
			return contractErr("invalid_input", "request_id was used for another operation")
		}
		var out map[string]any
		if err := json.Unmarshal(stored, &out); err != nil {
			return s.contractResult(nil, err)
		}
		return out
	}
	result, err := run()
	out := s.contractResult(result, err)
	if err != nil {
		return out
	} // Roll back the claim; unavailable is always retryable.
	raw, err := json.Marshal(out)
	if err != nil {
		return s.contractResult(nil, err)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE contract_answers SET result=$3::jsonb WHERE sender=$1 AND request_id=$2`, env.Sender, env.RequestID, string(raw)); err != nil {
		return s.contractResult(nil, err)
	}
	if err := tx.Commit(); err != nil {
		return s.contractResult(nil, err)
	}
	return out
}

// purgeContractAnswers drops stored answers past the retention, in the current
// table and in contract_request_ids, which held them before they were keyed to
// the sender, and the send outage notes that go with them.
func (s *Server) purgeContractAnswers(ctx context.Context) error {
	cutoff := s.now().Add(-time.Duration(contractRequestRetentionDays) * hoursPerDay)
	for _, q := range []string{`DELETE FROM contract_answers WHERE created_at < $1`, `DELETE FROM contract_request_ids WHERE created_at < $1`, `DELETE FROM sms_send_outages WHERE created_at < $1`} {
		if _, err := s.c.DB.ExecContext(ctx, q, cutoff); err != nil {
			return err
		}
	}
	return nil
}

func (s *Server) contractPhoneArtifact(w http.ResponseWriter, r *http.Request) {
	s.contractArtifact(w, r, "phone/artifact")
}
func (s *Server) contractMeetingsArtifact(w http.ResponseWriter, r *http.Request) {
	s.contractArtifact(w, r, "meetings/artifact")
}

func (s *Server) contractArtifact(w http.ResponseWriter, r *http.Request, op string) {
	env, _, ok := s.readContract(w, r)
	if !ok {
		return
	}
	writeJSON(w, httpOK, s.withIdempotency(r.Context(), op, env, func() (any, error) {
		var in struct {
			Ref string `json:"ref"`
		}
		if err := json.Unmarshal(env.Input, &in); err != nil || in.Ref == "" {
			return nil, errInput("ref is required")
		}
		ct, body, err := s.Download(r.Context(), in.Ref)
		if err != nil {
			return nil, err
		}
		if ct == "" {
			ct = "audio/mpeg"
		}
		return map[string]any{
			"content_type": ct,
			"bytes_base64": base64.StdEncoding.EncodeToString(body),
		}, nil
	}))
}

type inputErr struct{ msg string }

func (e *inputErr) Error() string { return e.msg }

func errInput(msg string) error { return &inputErr{msg: msg} }

func (s *Server) contractPhoneTranscript(w http.ResponseWriter, r *http.Request) {
	s.contractTranscript(w, r, "phone/transcript", false)
}
func (s *Server) contractMeetingsTranscript(w http.ResponseWriter, r *http.Request) {
	s.contractTranscript(w, r, "meetings/transcript", true)
}

func (s *Server) contractTranscript(w http.ResponseWriter, r *http.Request, op string, meeting bool) {
	env, _, ok := s.readContract(w, r)
	if !ok {
		return
	}
	writeJSON(w, httpOK, s.withIdempotency(r.Context(), op, env, func() (any, error) {
		var in struct {
			Ref string `json:"ref"`
		}
		if err := json.Unmarshal(env.Input, &in); err != nil || in.Ref == "" {
			return nil, errInput("ref is required")
		}
		return s.fetchTranscript(r.Context(), in.Ref, meeting)
	}))
}

func (s *Server) fetchTranscript(ctx context.Context, ref string, meeting bool) (map[string]any, error) {
	ref = strings.TrimSpace(ref)
	switch {
	case strings.HasPrefix(ref, "voicemail:"), strings.HasPrefix(ref, "vm:"), strings.HasPrefix(ref, "transcript:vm:"):
		id := ref
		for _, p := range []string{"transcript:vm:", "voicemail:", "vm:"} {
			if strings.HasPrefix(id, p) {
				id = strings.TrimPrefix(id, p)
				break
			}
		}
		vm, err := s.GetVoicemail(ctx, id)
		if err != nil {
			return nil, err
		}
		switch {
		case vm.Transcription.Status == transcriptionNone, vm.Transcription.Status == transcriptionReady && strings.TrimSpace(vm.Transcription.Content) == "":
			// Ready with no words is as final as none (Unified needs status 2 and text).
			return map[string]any{"available": false, "text": nil, "content_type": "text/plain", "reason": "none"}, nil
		case vm.Transcription.Status == transcriptionReady:
			return map[string]any{"available": true, "text": vm.Transcription.Content, "content_type": "text/plain", "reason": nil}, nil
		default:
			return map[string]any{"available": false, "text": nil, "content_type": "text/plain", "reason": "pending"}, nil
		}
	case strings.HasPrefix(ref, "recording:"), strings.HasPrefix(ref, "rec:"), strings.HasPrefix(ref, "transcript:rec:"):
		id := ref
		for _, p := range []string{"transcript:rec:", "recording:", "rec:"} {
			if strings.HasPrefix(id, p) {
				id = strings.TrimPrefix(id, p)
				break
			}
		}
		text, ct, err := s.GetRecordingTranscript(ctx, id)
		if err != nil {
			// MOD-ZOM-04: a transcript Zoom refuses (12001) or doesn't have yet is
			// pending, so the phone module's Doc Tender fallback applies.
			return transcriptFailure(err, "pending")
		}
		return transcriptText(text, ct, "pending"), nil
	case strings.HasPrefix(ref, "meeting-transcript:"), strings.HasPrefix(ref, "transcript:"):
		return s.meetingTranscript(ctx, strings.TrimPrefix(strings.TrimPrefix(ref, "meeting-transcript:"), "transcript:"))
	default:
		if meeting {
			return s.meetingTranscript(ctx, ref)
		}
		return map[string]any{"available": false, "text": nil, "content_type": "text/plain", "reason": "pending"}, nil
	}
}

// meetingTranscript is best effort, as Unified's getMeetingTranscript: a meeting
// with no cloud recording or no TRANSCRIPT file is a result, not an error.
func (s *Server) meetingTranscript(ctx context.Context, meetingUUID string) (map[string]any, error) {
	text, ct, err := s.GetMeetingTranscript(ctx, meetingUUID)
	if err != nil {
		return transcriptFailure(err, "no transcript recording file")
	}
	return transcriptText(text, ct, "no transcript recording file"), nil
}

// transcriptText answers a downloaded transcript. An empty body is not available.
// The contract allows only text/vtt and text/plain.
func transcriptText(text, ct, emptyReason string) map[string]any {
	ct = transcriptContentType(ct)
	if strings.TrimSpace(text) == "" {
		return map[string]any{"available": false, "text": nil, "content_type": ct, "reason": emptyReason}
	}
	return map[string]any{"available": true, "text": text, "content_type": ct, "reason": nil}
}

func transcriptContentType(ct string) string {
	if strings.EqualFold(ct, "text/plain") {
		return "text/plain"
	}
	return "text/vtt"
}

// Zoom has no phone that runs inside a Togavsu page: the core frames module pages
// without their own origin, so Zoom's embedded phone can't sign in there. The
// contract still requires an answer to softphone.
func (s *Server) contractPhoneSoftphone(w http.ResponseWriter, r *http.Request) {
	if _, _, ok := s.readContract(w, r); !ok {
		return
	}
	writeJSON(w, httpOK, contractErr("unsupported", "Zoom calls open in the Zoom app."))
}

// zoomCallScheme is the address Zoom documents for another product to start a call
// in the installed Zoom app: zoomphonecall://<number>.
const zoomCallScheme = "zoomphonecall://"

// contractPhonePlaceCall answers with the address that opens the Zoom app on the
// number. Zoom hasn't placed the call, so accepted is false, and no Zoom API
// request is made. The same input always gives the same answer.
func (s *Server) contractPhonePlaceCall(w http.ResponseWriter, r *http.Request) {
	env, _, ok := s.readContract(w, r)
	if !ok {
		return
	}
	var in struct {
		ToE164 string `json:"to_e164"`
	}
	if err := json.Unmarshal(env.Input, &in); err != nil || !e164Pattern.MatchString(in.ToE164) {
		writeJSON(w, httpOK, contractErr("invalid_input", "to_e164 must be a phone number in E.164 form, such as +15555550100."))
		return
	}
	writeJSON(w, httpOK, contractOK(map[string]any{"accepted": false, "open_url": zoomCallScheme + in.ToE164}))
}

func (s *Server) contractPhoneStaffMapping(w http.ResponseWriter, r *http.Request) {
	s.contractStaffMapping(w, r, "phone/staff_mapping")
}
func (s *Server) contractMeetingsStaffMapping(w http.ResponseWriter, r *http.Request) {
	s.contractStaffMapping(w, r, "meetings/staff_mapping")
}

func (s *Server) contractStaffMapping(w http.ResponseWriter, r *http.Request, op string) {
	env, _, ok := s.readContract(w, r)
	if !ok {
		return
	}
	writeJSON(w, httpOK, s.withIdempotency(r.Context(), op, env, func() (any, error) {
		users, err := s.ListUsers(r.Context())
		if err != nil {
			return nil, err
		}
		out := make([]map[string]string, zero, len(users))
		for _, u := range users {
			name := u.DisplayName
			if name == "" {
				name = strings.TrimSpace(u.FirstName + " " + u.LastName)
			}
			row := map[string]string{
				"provider_user_id": u.ID,
				"email":            u.Email,
				"display_name":     name,
			}
			out = append(out, row)

		}
		return map[string]any{"users": out}, nil
	}))
}

func (s *Server) contractPhoneBackfill(w http.ResponseWriter, r *http.Request) {
	env, _, ok := s.readContract(w, r)
	if !ok {
		return
	}
	writeJSON(w, httpOK, s.withIdempotency(r.Context(), "phone/backfill", env, func() (any, error) {
		var in struct {
			From string `json:"from"`
			To   string `json:"to"`
		}
		if err := json.Unmarshal(env.Input, &in); err != nil || in.From == "" || in.To == "" {
			return nil, errInput("from and to are required")
		}
		from, err := time.Parse(time.RFC3339, in.From)
		if err != nil {
			return nil, errInput("from must be RFC 3339")
		}
		to, err := time.Parse(time.RFC3339, in.To)
		if err != nil || to.Before(from) {
			return nil, errInput("to must be RFC 3339 and no earlier than from")
		}
		rows, err := s.ListCallHistory(r.Context(), from, to)
		if err != nil {
			return nil, err
		}
		queued := zero
		for _, row := range rows {
			data, ok := zoom.CallHistoryEvent(row)
			if !ok {
				continue
			}
			raw, err := json.Marshal(data)
			if err != nil {
				return nil, err
			}
			added, err := s.insertInbox(r.Context(), "backfill", raw, true, "", true)
			if err != nil {
				return nil, err
			}
			if added {
				queued++
			}
		}
		return map[string]any{"queued": queued}, nil
	}))
}

func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

func nullEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func (s *Server) contractMeetingsSummary(w http.ResponseWriter, r *http.Request) {
	env, _, ok := s.readContract(w, r)
	if !ok {
		return
	}
	writeJSON(w, httpOK, s.withIdempotency(r.Context(), "meetings/summary", env, func() (any, error) {
		var in struct {
			Ref string `json:"ref"`
		}
		if err := json.Unmarshal(env.Input, &in); err != nil || in.Ref == "" {
			return nil, errInput("ref is required")
		}
		uuid := in.Ref
		for _, p := range []string{"meeting-summary:", "summary:"} {
			uuid = strings.TrimPrefix(uuid, p)
		}
		text, err := s.GetMeetingSummary(r.Context(), uuid)
		if err != nil {
			var ze *zoomAPIError
			if errors.As(err, &ze) && (ze.code() == zoomTranscriptDisabled || ze.Status == httpBadRequest || ze.Status == httpForbidden || ze.Status == httpNotFound) {
				return map[string]any{"text": nil}, nil
			}
			return nil, err
		}
		if strings.TrimSpace(text) == "" {
			return map[string]any{"text": nil}, nil
		}
		return map[string]any{"text": text}, nil
	}))
}

func (s *Server) contractMeetingsCreateLink(w http.ResponseWriter, r *http.Request) {
	env, _, ok := s.readContract(w, r)
	if !ok {
		return
	}
	writeJSON(w, httpOK, s.withIdempotency(r.Context(), "meetings/create_meeting_link", env, func() (any, error) {
		var in struct {
			CalendarEventID    string `json:"calendar_event_id"`
			Topic              string `json:"topic"`
			Start              string `json:"start"`
			DurationMinutes    int    `json:"duration_minutes"`
			HostProviderUserID string `json:"host_provider_user_id"`
		}
		if err := json.Unmarshal(env.Input, &in); err != nil {
			return nil, errInput("invalid input")
		}
		if in.HostProviderUserID == "" {
			return nil, errInput("host_provider_user_id is required")
		}
		if _, err := time.Parse(time.RFC3339, in.Start); err != nil {
			return nil, errInput("start must be RFC 3339")
		}
		if in.DurationMinutes < one {
			return nil, errInput("duration_minutes must be positive")
		}
		join, id, err := s.CreateMeeting(r.Context(), in.HostProviderUserID, in.Topic, in.Start, in.DurationMinutes)
		if err != nil {
			return nil, err
		}
		_ = in.CalendarEventID
		return map[string]any{
			"join_url":            join,
			"provider_meeting_id": id,
		}, nil
	}))
}

// transcriptFailure turns what Zoom says about a missing transcript into a
// not-available result. Zoom being down, a rate limit or a refused sign-in stays
// an error, so the caller gets unavailable and can retry.
func transcriptFailure(err error, missing string) (map[string]any, error) {
	not := func(reason string) (map[string]any, error) {
		return map[string]any{"available": false, "text": nil, "content_type": "text/vtt", "reason": reason}, nil
	}
	var ze *zoomAPIError
	var oe *operationError
	switch {
	case errors.Is(err, errTranscriptMissing):
		return not("no transcript recording file")
	case errors.As(err, &ze) && (ze.code() == zoomTranscriptDisabled || ze.Status == httpBadRequest || ze.Status == httpForbidden):
		return not("pending")
	case errors.As(err, &ze) && ze.Status >= httpBadRequest && ze.Status < httpServerErr && ze.Status != httpUnauthorized && ze.Status != httpTooMany:
		return not(missing)
	case errors.As(err, &oe) && oe.Code == "expired":
		return not(missing)
	default:
		return nil, err
	}
}
