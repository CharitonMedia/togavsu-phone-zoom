package phonezoom

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/CharitonMedia/togavsu-phone-zoom/internal/zoom"
	"github.com/google/uuid"
)

// Zoom texting (PRD section 9): sms.provider.v1 on the same Zoom
// server-to-server app the firm configured for calls. A provider_number_id is
// the Zoom number in E.164 form, so an inbound webhook names it without a lookup.

var e164Pattern = regexp.MustCompile(`^\+[1-9][0-9]{6,14}$`)

// smsNumber is one SMS-enabled Zoom Phone number and who it sends as.
type smsNumber struct {
	E164         string
	Label        string
	AssigneeID   string
	AssigneeType string
}

// shared reports a number that belongs to a call queue or shared line group.
func (n smsNumber) shared() bool { return !strings.EqualFold(n.AssigneeType, "user") }

// SMSNumbers lists the account's Zoom Phone numbers that can text and are
// assigned to a user, a call queue or a shared line group.
func (s *Server) SMSNumbers(ctx context.Context) ([]smsNumber, error) {
	var out []smsNumber
	seen := map[string]bool{}
	q := url.Values{"type": {"assigned"}, "page_size": {strconv.Itoa(phoneNumbersPageSize)}}
	for {
		var page struct {
			PhoneNumbers []struct {
				ID          string   `json:"id"`
				Number      string   `json:"number"`
				DisplayName string   `json:"display_name"`
				Capability  []string `json:"capability"`
				Assignee    *struct {
					ID   string `json:"id"`
					Name string `json:"name"`
					Type string `json:"type"`
				} `json:"assignee"`
			} `json:"phone_numbers"`
			Next string `json:"next_page_token"`
		}
		if err := s.zoomJSON(ctx, http.MethodGet, "/phone/numbers?"+q.Encode(), nil, &page); err != nil {
			return nil, err
		}
		for _, n := range page.PhoneNumbers {
			if n.Assignee == nil || n.Assignee.ID == "" || !smsCapable(n.Capability) || !smsAssignee(n.Assignee.Type) {
				continue
			}
			e164 := strings.TrimSpace(n.Number)
			if !e164Pattern.MatchString(e164) {
				continue
			}
			label := strings.TrimSpace(n.DisplayName)
			if label == "" {
				label = strings.TrimSpace(n.Assignee.Name)
			}
			if label == "" {
				label = e164
			}
			out = append(out, smsNumber{E164: e164, Label: label, AssigneeID: n.Assignee.ID, AssigneeType: n.Assignee.Type})
		}
		if page.Next == "" {
			return out, nil
		}
		if seen[page.Next] {
			return nil, fmt.Errorf("Zoom repeated a pagination token")
		}
		seen[page.Next] = true
		q.Set("next_page_token", page.Next)
	}
}

func smsCapable(capability []string) bool {
	for _, c := range capability {
		if strings.EqualFold(strings.TrimSpace(c), "sms") {
			return true
		}
	}
	return false
}

// smsAssignee keeps numbers that send as a user or as a shared line: a call
// queue or a shared line group.
func smsAssignee(t string) bool {
	switch strings.ToLower(strings.TrimSpace(t)) {
	case "user", "callqueue", "sharedlinegroup":
		return true
	}
	return false
}

// zoomAttachment is one attachment in Zoom's send body.
type zoomAttachment struct {
	Base64 string `json:"base64_encoding"`
	Type   string `json:"type"`
}

// sendSMS posts one text through Zoom's SMS send API as the number's user or shared
// line. It returns Zoom's answer as its carrier record too; a refusal's record is
// on the zoomAPIError. shareLinks are the send's CORE-44 links, which the module
// has already read into attachments; any of them Zoom repeats is removed from the
// record.
func (s *Server) sendSMS(ctx context.Context, from smsNumber, to, body string, attachments []zoomAttachment, shareLinks []string) (string, *carrierRecord, error) {
	in := map[string]any{
		"message":    body,
		"sender":     map[string]string{"user_id": from.AssigneeID, "phone_number": from.E164},
		"to_members": []map[string]string{{"phone_number": to}},
	}
	if len(attachments) > zero {
		in["attachments"] = attachments
	}
	payload, err := json.Marshal(in)
	if err != nil {
		return "", nil, err
	}
	resp, raw, err := s.zoomDo(ctx, http.MethodPost, "/phone/sms/messages", payload)
	if err != nil {
		return "", nil, err
	}
	record := s.newCarrierRecord(sourceAPIResponse, "send answer", s.now(), resp.Header, apiResponseRecordHeaders, raw, false, shareLinks)
	if resp.StatusCode < httpOK || resp.StatusCode >= three*hundred {
		return "", nil, &zoomAPIError{Status: resp.StatusCode, Body: raw, Record: record}
	}
	var out struct {
		MessageID string `json:"message_id"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return "", nil, err
	}
	if out.MessageID == "" {
		return "", nil, fmt.Errorf("Zoom accepted the text without a message id")
	}
	return out.MessageID, record, nil
}

// zoomSMSType is the attachment type Zoom's send API takes for a content type.
func zoomSMSType(ct string) string {
	switch {
	case ct == "image/png":
		return "PNG"
	case ct == "image/gif":
		return "GIF"
	case ct == "image/jpeg", ct == "image/jpg":
		return "JPG"
	case strings.HasPrefix(ct, "audio/"):
		return "AUDIO"
	case strings.HasPrefix(ct, "video/"):
		return "VIDEO"
	default:
		return "OTHER"
	}
}

// shareLinkPath is the path every CORE-44 file share link has: /share/f/ and
// one token. The module reads only that path, and only from the core.
var shareLinkPath = regexp.MustCompile(`^/share/f/[A-Za-z0-9_-]+$`)

// errShareRedirect is a share link read that a redirect tried to take off the
// core's origin.
var errShareRedirect = errors.New("a share link redirected away from the core")

// maxShareRedirects is net/http's own redirect limit, kept for share link reads.
var maxShareRedirects = ten

// shareOrigin is the scheme and host share links are read from: ShareOrigin, else Core.
func (s *Server) shareOrigin() (*url.URL, error) {
	base := s.c.ShareOrigin
	if base == "" {
		base = s.c.Core
	}
	o, err := url.Parse(base)
	if err != nil || (o.Scheme != "https" && o.Scheme != "http") || o.Host == "" {
		return nil, fmt.Errorf("phone-zoom: the core address is not an http or https origin")
	}
	return &url.URL{Scheme: o.Scheme, Host: o.Host}, nil
}

func sameOrigin(a, b *url.URL) bool {
	return strings.EqualFold(a.Scheme, b.Scheme) && strings.EqualFold(a.Host, b.Host)
}

// fetchShareLink reads one CORE-44 file share link, once. The link is a signed
// address: it is never stored, logged or returned, and errors never carry it.
// Only its /share/f/ path is used, read from the core's own origin; plain http
// is taken only when that origin is http, and a redirect off it is refused.
func (s *Server) fetchShareLink(ctx context.Context, link string) (zoomAttachment, error) {
	notLink := errInput("each media entry must be a file share link from Togavsu")
	origin, err := s.shareOrigin()
	if err != nil {
		return zoomAttachment{}, err
	}
	u, err := url.Parse(link)
	if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || !shareLinkPath.MatchString(u.EscapedPath()) {
		return zoomAttachment{}, notLink
	}
	if u.Scheme != "https" && (u.Scheme != "http" || origin.Scheme != "http") {
		return zoomAttachment{}, notLink
	}
	target := &url.URL{Scheme: origin.Scheme, Host: origin.Host, Path: u.Path}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target.String(), nil)
	if err != nil {
		return zoomAttachment{}, notLink
	}
	client := *s.c.HTTP
	client.CheckRedirect = func(next *http.Request, via []*http.Request) error {
		if !sameOrigin(next.URL, origin) {
			return errShareRedirect
		}
		if len(via) >= maxShareRedirects {
			return fmt.Errorf("phone-zoom: too many redirects reading a share link")
		}
		return nil
	}
	resp, err := client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return zoomAttachment{}, ctx.Err()
		}
		if errors.Is(err, errShareRedirect) {
			s.c.Log.Printf("phone-zoom: a text attachment's share link redirected away from the core; not followed")
			return zoomAttachment{}, notLink
		}
		s.c.Log.Printf("phone-zoom: a text attachment could not be read from its share link")
		return zoomAttachment{}, &operationError{Code: "unavailable", Message: "The attached file couldn't be read from Togavsu. Try again."}
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusGone:
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, int64(maxBodyBytes)))
		return zoomAttachment{}, &operationError{Code: "not_found", Message: "The attached file's link has expired. Attach the file again."}
	case resp.StatusCode < httpOK || resp.StatusCode >= three*hundred:
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, int64(maxBodyBytes)))
		return zoomAttachment{}, &operationError{Code: "unavailable", Message: "The attached file couldn't be read from Togavsu. Try again."}
	}
	raw, err := readBounded(resp.Body, int64(zoomSMSAttachmentMaxBytes))
	var oe *operationError
	if errors.As(err, &oe) && oe.Code == "too_large" {
		return zoomAttachment{}, &operationError{Code: "too_large", Message: fmt.Sprintf("Zoom takes files up to %d MB in a text. This file is larger.", zoomSMSAttachmentMaxBytes/(one<<twenty))}
	}
	if err != nil {
		return zoomAttachment{}, &operationError{Code: "unavailable", Message: "The attached file couldn't be read from Togavsu. Try again."}
	}
	ct := mediaType(resp.Header.Get("Content-Type"))
	if ct == "" || ct == "application/octet-stream" {
		ct = mediaType(http.DetectContentType(raw))
	}
	return zoomAttachment{Base64: base64.StdEncoding.EncodeToString(raw), Type: zoomSMSType(ct)}, nil
}

func mediaType(ct string) string {
	if i := strings.Index(ct, ";"); i >= zero {
		ct = ct[:i]
	}
	return strings.ToLower(strings.TrimSpace(ct))
}

// Zoom's shared error codes that say the request or the app is wrong, not that
// a carrier refused the text: 300 is an invalid parameter, 124 an invalid access
// token and 4711 a token without the scope the call needs.
var (
	zoomInvalidParameter = three * hundred
	zoomInvalidToken     = hundred + twenty + four
	zoomMissingScope     = four*thousand + seven*hundred + ten + one
)

// smsRefusal reports Zoom refusing to carry the text itself, such as a number
// whose business texting (10DLC) registration Zoom hasn't approved: a 400 or 403
// with a Zoom code other than its shared invalid parameter, token and scope
// codes, or a 409 or 422. Everything else stays an error: a 404 or invalid
// parameter names what was wrong (smsSendError), and a sign-in failure, a rate
// limit or Zoom being down can be retried.
func smsRefusal(err error) (*zoomAPIError, bool) {
	var ze *zoomAPIError
	if !errors.As(err, &ze) {
		return nil, false
	}
	switch code := ze.code(); {
	case code == zoomInvalidParameter, code == zoomInvalidToken, code == zoomMissingScope:
		return ze, false
	case ze.Status == httpBadRequest, ze.Status == httpForbidden, ze.Status == httpConflict, ze.Status == httpUnprocessable:
		return ze, true
	}
	return ze, false
}

// smsSendError turns a Zoom answer that isn't a carrier refusal into a plain
// error naming the cause. It returns err unchanged for an outage, a rate limit
// or a failure that isn't Zoom's answer, so those stay retryable.
func smsSendError(err error) error {
	var ze *zoomAPIError
	if !errors.As(err, &ze) {
		return err
	}
	said := ze.message()
	if said == "" {
		said = "Zoom gave no reason."
	}
	switch code := ze.code(); {
	case code == zoomInvalidToken, code == zoomMissingScope:
		return &operationError{Code: "unavailable", Message: "Zoom refused the app's sign-in for texting: " + said + " Check the texting scopes on the Zoom setup tab."}
	case ze.Status == httpNotFound:
		return &operationError{Code: "not_found", Message: "Zoom couldn't find the sending user or number: " + said}
	case code == zoomInvalidParameter:
		return &operationError{Code: "invalid_input", Message: "Zoom refused the text as invalid: " + said}
	}
	return err
}

func (ze *zoomAPIError) message() string {
	var p struct {
		Message string `json:"message"`
	}
	_ = json.Unmarshal(ze.Body, &p)
	return strings.TrimSpace(p.Message)
}

// recordRefusal queues message.status failed for a refused send through the
// inbox, so the event reaches texting even if the core is briefly down. The
// row's body is the same for every retry of one request_id, so it is stored once.
func (s *Server) recordRefusal(ctx context.Context, requestID, providerMessageID string, ze *zoomAPIError) error {
	code := strconv.Itoa(ze.code())
	if ze.code() == zero {
		code = strconv.Itoa(ze.Status)
	}
	text := ze.message()
	if text == "" {
		text = "Zoom refused the text."
	}
	raw, err := json.Marshal(map[string]any{
		"event": zoom.SMSRefusedEvent,
		"payload": map[string]any{"object": map[string]any{
			"request_id":          requestID,
			"provider_message_id": providerMessageID,
			"error_code":          code,
			"error_text":          text,
		}},
	})
	if err != nil {
		return err
	}
	_, err = s.insertInbox(ctx, zoom.SMSRefusedEvent, raw, true, "", false)
	return err
}

func (s *Server) contractSMSNumbers(w http.ResponseWriter, r *http.Request) {
	env, _, ok := s.readContract(w, r)
	if !ok {
		return
	}
	writeJSON(w, httpOK, s.withIdempotency(r.Context(), "sms/numbers", env, func() (any, error) {
		numbers, err := s.SMSNumbers(r.Context())
		if err != nil {
			return nil, err
		}
		out := make([]map[string]any, zero, len(numbers))
		for _, n := range numbers {
			var user any
			if !n.shared() {
				user = n.AssigneeID
			}
			out = append(out, map[string]any{
				"provider_number_id": n.E164,
				"e164":               n.E164,
				"label":              n.Label,
				"provider_user_id":   user,
			})
		}
		return map[string]any{"numbers": out}, nil
	}))
}

func (s *Server) contractSMSSend(w http.ResponseWriter, r *http.Request) {
	env, _, ok := s.readContract(w, r)
	if !ok {
		return
	}
	ctx := r.Context()
	writeJSON(w, httpOK, s.withIdempotency(ctx, "sms/send", env, func() (any, error) {
		var in struct {
			ProviderNumberID string   `json:"provider_number_id"`
			ToE164           string   `json:"to_e164"`
			Body             string   `json:"body"`
			Media            []string `json:"media"`
		}
		if err := json.Unmarshal(env.Input, &in); err != nil {
			return nil, errInput("the send input is not readable")
		}
		if strings.TrimSpace(in.ProviderNumberID) == "" {
			return nil, errInput("provider_number_id is required")
		}
		if !e164Pattern.MatchString(in.ToE164) {
			return nil, errInput("to_e164 must be a phone number in E.164 form, like +15555550100")
		}
		if strings.TrimSpace(in.Body) == "" && len(in.Media) == zero {
			return nil, errInput("a text needs a body or a file")
		}
		numbers, err := s.SMSNumbers(ctx)
		if err != nil {
			return nil, err
		}
		var from *smsNumber
		for i := range numbers {
			if numbers[i].E164 == in.ProviderNumberID {
				from = &numbers[i]
			}
		}
		if from == nil {
			return nil, &operationError{Code: "not_found", Message: "Zoom can't text from this number. Check that it has texting turned on and is assigned in Zoom."}
		}
		attachments := make([]zoomAttachment, zero, len(in.Media))
		for _, link := range in.Media {
			a, err := s.fetchShareLink(ctx, link)
			var oe *operationError
			if errors.As(err, &oe) && oe.Code == "not_found" {
				outage, oerr := s.hadSendOutage(ctx, env)
				if oerr != nil {
					return nil, oerr
				}
				if outage {
					return nil, &operationError{Code: "not_found", Message: errOutageRetry}
				}
			}
			if err != nil {
				return nil, err
			}
			attachments = append(attachments, a)
		}
		id, record, err := s.sendSMS(ctx, *from, in.ToE164, in.Body, attachments, in.Media)
		ze, refused := smsRefusal(err)
		if err != nil && !refused {
			err = smsSendError(err)
			var named *operationError
			if !errors.As(err, &named) && len(attachments) > zero {
				// The share links are spent, so a retry of this request can't read
				// the files again. Say so now, and remember it for the retry.
				s.c.Log.Printf("phone-zoom: text send failed after its attachments were read: %v", err)
				if merr := s.markSendOutage(ctx, env); merr != nil {
					return nil, merr
				}
				return nil, &operationError{Code: "unavailable", Message: errOutageFirst}
			}
			return nil, err
		}
		if refused {
			// MOD-ZSM-04: a refusal is a failed status, stored under the request_id,
			// so the same request never sends again.
			// The id is the verified sender's and request_id's, so two consumers
			// that happen to share a request_id get two separate status events.
			refusedID := "refused-" + uuid.NewSHA1(uuid.NameSpaceOID, []byte(ID+":sms-refused:"+env.Sender+":"+env.RequestID)).String()
			if err := s.recordRefusal(ctx, env.RequestID, refusedID, ze); err != nil {
				return nil, err
			}
			return map[string]any{"provider_message_id": refusedID, "status": "failed", "carrier_record": ze.Record}, nil
		}
		return map[string]any{"provider_message_id": id, "status": "queued", "carrier_record": record}, nil
	}))
}

// Messages for a text Zoom couldn't take after its attachments were read.
const (
	errOutageFirst = "Zoom is unavailable, so the text wasn't sent. Its attached file was already read and its link works only once, so attach the file again when you send it again."
	errOutageRetry = "Zoom was unavailable when this text was first sent, and its attached file's link works only once. Attach the file again and send it."
)

// markSendOutage records that a send's share links were read but Zoom didn't take
// the text, keyed to the verified sender and request_id. No file or link is kept.
func (s *Server) markSendOutage(ctx context.Context, env contractEnvelope) error {
	if s.c.DB == nil {
		return fmt.Errorf("module database is unavailable")
	}
	_, err := s.c.DB.ExecContext(ctx, `INSERT INTO sms_send_outages(sender,request_id,created_at) VALUES($1,$2,$3) ON CONFLICT(sender,request_id) DO NOTHING`, env.Sender, env.RequestID, s.now())
	return err
}

func (s *Server) hadSendOutage(ctx context.Context, env contractEnvelope) (bool, error) {
	if s.c.DB == nil {
		return false, fmt.Errorf("module database is unavailable")
	}
	var n int
	err := s.c.DB.QueryRowContext(ctx, `SELECT count(*) FROM sms_send_outages WHERE sender=$1 AND request_id=$2`, env.Sender, env.RequestID).Scan(&n)
	return n > zero, err
}

// contractSMSMedia answers with an inbound attachment, fetched from Zoom with the
// app's token. The module keeps the attachment's address until texting confirms with
// media_filed that it saved the bytes, or until sms_inbox_days runs out, so every media
// call until then, a replay of the same request_id included, answers with the file.
// After that media answers expired. The answer is checked against the core's contract
// limit as the core will see it: the whole encoded answer, base64 and JSON envelope
// included, not the raw file size.
func (s *Server) contractSMSMedia(w http.ResponseWriter, r *http.Request) {
	env, _, ok := s.readContract(w, r)
	if !ok {
		return
	}
	out := s.withIdempotency(r.Context(), "sms/media", env, func() (any, error) {
		var in struct {
			MediaRef string `json:"media_ref"`
		}
		if err := json.Unmarshal(env.Input, &in); err != nil || !smsMediaRef(in.MediaRef) {
			return nil, errInput("media_ref must be a reference from a message.received event")
		}
		ct, body, err := s.smsMedia(r.Context(), in.MediaRef)
		if err != nil {
			return nil, err
		}
		return map[string]any{"content_type": ct, "bytes_base64": base64.StdEncoding.EncodeToString(body)}, nil
	})
	if ok, _ := out["ok"].(bool); ok {
		over, err := s.overContractLimit(r.Context(), out)
		switch {
		case err != nil:
			out = s.contractResult(nil, err)
		case over:
			out = contractErr("too_large", "The attachment is larger than the core's contract size limit.")
		}
	}
	writeJSON(w, httpOK, out)
}

func smsMediaRef(ref string) bool {
	return strings.HasPrefix(ref, zoom.SMSAttachmentRefPrefix) && strings.TrimPrefix(ref, zoom.SMSAttachmentRefPrefix) != ""
}

// encodedSize is the number of bytes writeJSON sends for v.
func encodedSize(v any) (int64, error) {
	var b bytes.Buffer
	if err := json.NewEncoder(&b).Encode(v); err != nil {
		return int64(zero), err
	}
	return int64(b.Len()), nil
}

// overContractLimit reports whether an answer, encoded as writeJSON sends it, is
// bigger than the core's modules.contract_call_max_bytes setting, so the core would
// refuse it.
func (s *Server) overContractLimit(ctx context.Context, answer any) (bool, error) {
	if s.c.ContractCallMaxBytes == nil {
		return false, fmt.Errorf("core contract byte limit reader is unavailable")
	}
	n, err := s.c.ContractCallMaxBytes(ctx)
	if err != nil {
		return false, err
	}
	size, err := encodedSize(answer)
	if err != nil {
		return false, err
	}
	return size > n, nil
}

// contractSMSMediaFiled is texting's word that it has saved one attachment's bytes,
// filed on a matter or held in its own staging. The module lets go of the attachment's
// Zoom address at once, and media answers expired for that ref from then on. It is
// idempotent: an unknown ref, one already confirmed and one already let go of by the
// sms_inbox_days purge all answer ok. Only text attachment refs are ever touched.
func (s *Server) contractSMSMediaFiled(w http.ResponseWriter, r *http.Request) {
	env, _, ok := s.readContract(w, r)
	if !ok {
		return
	}
	var in struct {
		MediaRef string `json:"media_ref"`
	}
	if err := json.Unmarshal(env.Input, &in); err != nil || strings.TrimSpace(in.MediaRef) == "" {
		writeJSON(w, httpOK, contractErr("invalid_input", "media_ref is required"))
		return
	}
	if !smsMediaRef(in.MediaRef) {
		// Not a text attachment this module ever gave out: nothing to let go of.
		writeJSON(w, httpOK, contractOK(map[string]any{}))
		return
	}
	writeJSON(w, httpOK, s.contractResult(map[string]any{}, s.smsMediaFiled(r.Context(), in.MediaRef)))
}

func (s *Server) smsMediaFiled(ctx context.Context, ref string) error {
	if s.c.DB == nil {
		return fmt.Errorf("module database is unavailable")
	}
	tx, err := s.c.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	res, err := tx.ExecContext(ctx, `DELETE FROM artifact_locations WHERE ref=$1`, ref)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n > int64(zero) {
		if _, err := tx.ExecContext(ctx, `INSERT INTO sms_media_gone(ref,gone_at) VALUES($1,$2) ON CONFLICT(ref) DO NOTHING`, ref, s.now()); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// smsMedia fetches an inbound attachment by its id with the app's token.
func (s *Server) smsMedia(ctx context.Context, ref string) (string, []byte, error) {
	if s.c.DB == nil {
		return "", nil, fmt.Errorf("module database is unavailable")
	}
	var location string
	err := s.c.DB.QueryRowContext(ctx, `SELECT download_url FROM artifact_locations WHERE ref=$1`, ref).Scan(&location)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			var gone int
			if err := s.c.DB.QueryRowContext(ctx, `SELECT count(*) FROM sms_media_gone WHERE ref=$1`, ref).Scan(&gone); err != nil {
				return "", nil, err
			}
			if gone > zero {
				return "", nil, &operationError{Code: "expired", Message: "Zoom texting no longer holds this attachment."}
			}
			return "", nil, &operationError{Code: "not_found", Message: "Zoom sent no attachment with this reference."}
		}
		return "", nil, err
	}
	ct, body, err := s.downloadURL(ctx, location)
	var oe *operationError
	if errors.As(err, &oe) && oe.Code == "too_large" {
		return "", nil, &operationError{Code: "too_large", Message: "The attachment is larger than the core's contract size limit."}
	}
	if errors.As(err, &oe) && oe.Code == "expired" {
		return "", nil, &operationError{Code: "expired", Message: "Zoom no longer has this attachment."}
	}
	if err != nil {
		return "", nil, err
	}
	if ct == "" || ct == "application/octet-stream" {
		ct = mediaType(http.DetectContentType(body))
	}
	return ct, body, nil
}

// pushBindingEvent posts one sms.provider.v1 event in the binding envelope,
// which the core delivers to every linked texting consumer.
func (s *Server) pushBindingEvent(ctx context.Context, contract, event string, data map[string]any, eventID string) error {
	body, err := json.Marshal(map[string]any{
		"contract":    contract,
		"event":       event,
		"event_id":    eventID,
		"occurred_at": s.now().UTC().Format(time.RFC3339Nano),
		"data":        data,
	})
	if err != nil {
		return err
	}
	resp, err := s.request(ctx, http.MethodPost, "/api/v1/modules/contracts/"+contract+"/events", "", map[string]string{
		"Content-Type":    "application/json",
		"Idempotency-Key": eventID,
	}, bytes.NewReader(body))
	if err != nil {
		return err
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	return resp.Body.Close()
}
