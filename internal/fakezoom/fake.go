// Package fakezoom is a local Zoom OAuth + REST stand-in for phone-zoom tests.
// No test reaches zoom.us; every call is answered here (MOD-ZOM-07).
package fakezoom

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"github.com/google/uuid"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// Request is one recorded HTTP exchange against the fake.
type Request struct {
	Method string
	Path   string
	Query  url.Values
	Header http.Header
	Body   []byte
}

// CallHistoryEntry is one row of GET /phone/call_history in the live shape
// (Unified's backfill, live-verified): its field names differ from the
// *_call_log_completed webhook (caller_did_number, call_result, start_time,
// end_time, caller_user_id/callee_user_id).
type CallHistoryEntry struct {
	ID              string `json:"id"`
	CallID          string `json:"call_id,omitempty"`
	Direction       string `json:"direction,omitempty"`
	CallerDIDNumber string `json:"caller_did_number,omitempty"`
	CalleeDIDNumber string `json:"callee_did_number,omitempty"`
	CallerName      string `json:"caller_name,omitempty"`
	CalleeName      string `json:"callee_name,omitempty"`
	CallerUserID    string `json:"caller_user_id,omitempty"`
	CalleeUserID    string `json:"callee_user_id,omitempty"`
	CallResult      string `json:"call_result,omitempty"`
	StartTime       string `json:"start_time,omitempty"`
	EndTime         string `json:"end_time,omitempty"`
	Duration        int    `json:"duration,omitempty"`
}

// Voicemail is scriptable per-id voice_mails detail state.
type Voicemail struct {
	Status      int
	Content     string
	DownloadURL string
}

// Recording is a Zoom Phone recording list item.
type Recording struct {
	ID          string `json:"id"`
	CallID      string `json:"call_id,omitempty"`
	DownloadURL string `json:"download_url,omitempty"`
	FileURL     string `json:"file_url,omitempty"`
}

// MeetingSummary is AI Companion summary detail / list item.
type MeetingSummary struct {
	MeetingUUID      string           `json:"meeting_uuid"`
	MeetingID        int64            `json:"meeting_id,omitempty"`
	MeetingTopic     string           `json:"meeting_topic,omitempty"`
	MeetingHostID    string           `json:"meeting_host_id,omitempty"`
	MeetingHostEmail string           `json:"meeting_host_email,omitempty"`
	MeetingStartTime string           `json:"meeting_start_time,omitempty"`
	MeetingEndTime   string           `json:"meeting_end_time,omitempty"`
	SummaryTitle     string           `json:"summary_title,omitempty"`
	SummaryOverview  string           `json:"summary_overview,omitempty"`
	SummaryDetails   []SummarySection `json:"summary_details,omitempty"`
	NextSteps        []string         `json:"next_steps,omitempty"`
	SummaryContent   string           `json:"summary_content,omitempty"`
}

// SummarySection is one labeled section of an AI Companion meeting summary.
type SummarySection struct {
	Label   string `json:"label,omitempty"`
	Summary string `json:"summary,omitempty"`
}

// MeetingRecordingFile is one cloud recording file on a meeting.
type MeetingRecordingFile struct {
	ID            string `json:"id,omitempty"`
	FileType      string `json:"file_type,omitempty"`
	FileExtension string `json:"file_extension,omitempty"`
	DownloadURL   string `json:"download_url,omitempty"`
	RecordingType string `json:"recording_type,omitempty"`
}

type meetingCreate struct {
	JoinURL   string
	MeetingID string
}

// Server is a local Zoom OAuth + /v2 API. Both live under URL.
type Server struct {
	URL string

	srv  *httptest.Server
	host string // host:port from Listener, as returned in URL

	mu sync.Mutex

	record   bool
	requests []Request

	accessToken string
	tokenScope  string
	expiresIn   int

	users               []map[string]any
	phoneUsers          map[string]map[string]any
	callHistory         []CallHistoryEntry
	voicemails          map[string]Voicemail
	refuseTX            map[string]int // recording id -> Zoom error code
	transcripts         map[string]string
	recordings          []Recording
	summaries           map[string]MeetingSummary
	meetingRecs         map[string][]MeetingRecordingFile
	creates             map[string]meetingCreate
	callHistoryPageSize int
	failures            map[string]int
	failOnce            map[string]int
	retryAfter          map[string]string
	audio               map[string][]byte // path after /v2 → bytes
	contentTypes        map[string]string // path after /v2 → Content-Type, else audio/wav

	phoneNumbers         []PhoneNumber
	phoneNumbersPageSize int
	smsRefusals          map[string]smsRefusal // sender number → scripted refusal
	sentSMS              []SentSMS
	smsAttempts          int
	smsAnswers           [][]byte
}

// Config supplies fake protocol responses from each test.
type Config struct {
	TokenExpiresIn int
}

// Start launches the fake on a loopback listener and registers cleanup.
func Start(t testing.TB, config Config) *Server {
	t.Helper()
	s := &Server{
		accessToken: uuid.NewString(),
		failures:    map[string]int{}, failOnce: map[string]int{}, retryAfter: map[string]string{},
		tokenScope:   "phone:read:admin meeting:write:admin",
		expiresIn:    config.TokenExpiresIn,
		phoneUsers:   map[string]map[string]any{},
		voicemails:   map[string]Voicemail{},
		refuseTX:     map[string]int{},
		transcripts:  map[string]string{},
		summaries:    map[string]MeetingSummary{},
		meetingRecs:  map[string][]MeetingRecordingFile{},
		creates:      map[string]meetingCreate{},
		audio:        map[string][]byte{},
		contentTypes: map[string]string{},
		smsRefusals:  map[string]smsRefusal{},
		users: []map[string]any{
			{
				"id":           "zu_jordan_testwell",
				"email":        "jordan@example-law.test",
				"first_name":   "Jordan",
				"last_name":    "Testwell",
				"display_name": "Jordan Testwell",
				"status":       "active",
				"type":         one,
			},
		},
	}
	s.phoneUsers["zu_jordan_testwell"] = map[string]any{
		"id":               "zpu_jordan",
		"email":            "jordan@example-law.test",
		"extension_number": "1001",
		"phone_numbers":    []map[string]string{{"number": "+15555550101"}},
	}
	s.srv = httptest.NewServer(http.HandlerFunc(s.serve))
	s.URL = s.srv.URL
	u, err := url.Parse(s.URL)
	if err != nil {
		t.Fatalf("fakezoom: parse URL: %v", err)
	}
	s.host = u.Host
	t.Cleanup(s.srv.Close)
	return s
}

// RecordRequests turns on request capture for later Requests() assertions.
func (s *Server) RecordRequests() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.record = true
	s.requests = nil
}

// Requests returns a copy of captured requests (oldest first).
func (s *Server) Requests() []Request {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]Request, len(s.requests))
	copy(out, s.requests)
	return out
}

// SetVoicemail scripts GET /phone/voice_mails/{id}.
// Status 2 includes content; 999 means none. All other statuses are pending.
func (s *Server) SetVoicemail(id string, status int, content, downloadURL string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if downloadURL == "" {
		downloadURL = s.URL + "/v2/download/voicemail/" + url.PathEscape(id)
	}
	s.voicemails[id] = Voicemail{Status: status, Content: content, DownloadURL: downloadURL}
	if _, ok := s.audio["/download/voicemail/"+id]; !ok {
		s.audio["/download/voicemail/"+id] = []byte("RIFF....WAVEfmt fake-voicemail-audio")
	}
}

// RefuseRecordingTranscript makes GET /phone/recording_transcript/download/{id}
// return HTTP forbidden with Zoom JSON {code, message}.
func (s *Server) RefuseRecordingTranscript(id string, code int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if code == zero {
		code = zoomTranscriptDisabled
	}
	s.refuseTX[id] = code
}

// SetRecordingTranscript scripts a successful transcript download body for id.
func (s *Server) SetRecordingTranscript(id, body string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.transcripts[id] = body
	delete(s.refuseTX, id)
}

// SetMeeting scripts POST /users/{userId}/meetings → {id, join_url}.
func (s *Server) SetMeeting(userID, joinURL, meetingID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if joinURL == "" {
		joinURL = "https://example-law.test/j/" + meetingID
	}
	s.creates[userID] = meetingCreate{JoinURL: joinURL, MeetingID: meetingID}
}

// AddCallHistory appends a call_history row.
func (s *Server) AddCallHistory(e CallHistoryEntry) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if e.CallerDIDNumber == "" {
		e.CallerDIDNumber = syntheticCallerE164
	}
	s.callHistory = append(s.callHistory, e)
}

// AddRecording appends a phone recording list item. Empty DownloadURL gets a fake audio URL.
func (s *Server) AddRecording(r Recording) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if r.DownloadURL == "" {
		r.DownloadURL = s.URL + "/v2/download/recording/" + url.PathEscape(r.ID)
	}
	s.recordings = append(s.recordings, r)
	s.audio["/download/recording/"+r.ID] = []byte("RIFF....WAVEfmt fake-recording-audio")
}

// SetMeetingSummary scripts GET /meetings/{uuid}/meeting_summary and list membership.
func (s *Server) SetMeetingSummary(sum MeetingSummary) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.summaries[sum.MeetingUUID] = sum
}

// SetMeetingRecordings scripts GET /meetings/{uuid}/recordings.
func (s *Server) SetMeetingRecordings(meetingUUID string, files []MeetingRecordingFile) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.meetingRecs[meetingUUID] = files
}

// SetAudio serves raw bytes at /v2/download/{kind}/{id}.
func (s *Server) SetAudio(kind, id string, body []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.audio["/download/"+kind+"/"+id] = body
}

// Client returns an http.Client whose Transport refuses any host other than this
// fake's listener (127.0.0.1 and localhost of the same port are both allowed).
// Production Zoom code under test should use this client.
func (s *Server) Client() *http.Client {
	return &http.Client{Transport: &hostGuard{allowed: s.host}}
}

type hostGuard struct {
	allowed string // host:port from the fake URL
}

func (g *hostGuard) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL == nil {
		return nil, fmt.Errorf("fakezoom: refuse request with nil URL")
	}
	if !hostAllowed(g.allowed, req.URL.Host) {
		return nil, fmt.Errorf("fakezoom: refuse host %q (only %q / localhost twin)", req.URL.Host, g.allowed)
	}
	return http.DefaultTransport.RoundTrip(req)
}

// hostAllowed accepts the exact listener host, or the localhost↔127.0.0.1 twin on the same port.
func hostAllowed(allowed, got string) bool {
	if got == allowed {
		return true
	}
	ah, ap, errA := net.SplitHostPort(allowed)
	gh, gp, errG := net.SplitHostPort(got)
	if errA != nil || errG != nil || ap != gp {
		return false
	}
	return loopbackTwin(ah, gh)
}

func loopbackTwin(a, b string) bool {
	a = strings.ToLower(a)
	b = strings.ToLower(b)
	if a == b {
		return true
	}
	pair := map[string]bool{"127.0.0.1": true, "localhost": true}
	return pair[a] && pair[b]
}

func (s *Server) serve(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	_ = r.Body.Close()
	if s.maybeRecord(r, body) {
		// recorded
	}

	path := r.URL.Path
	switch {
	case r.Method == http.MethodPost && path == "/oauth/token":
		s.handleToken(w, r)
		return
	case strings.HasPrefix(path, "/v2/"):
		s.handleAPI(w, r, strings.TrimPrefix(path, "/v2"), body)
		return
	}
	http.NotFound(w, r)
}

func (s *Server) maybeRecord(r *http.Request, body []byte) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.record {
		return false
	}
	h := r.Header.Clone()
	s.requests = append(s.requests, Request{
		Method: r.Method,
		Path:   r.URL.Path,
		Query:  r.URL.Query(),
		Header: h,
		Body:   append([]byte(nil), body...),
	})
	return true
}

func (s *Server) handleToken(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	if q.Get("grant_type") != "account_credentials" {
		writeJSON(w, httpBadRequest, map[string]any{"reason": "invalid_grant", "error": "unsupported_grant_type"})
		return
	}
	if q.Get("account_id") == "" {
		writeJSON(w, httpBadRequest, map[string]any{"reason": "invalid_request", "error": "missing account_id"})
		return
	}
	user, pass, ok := parseBasic(r.Header.Get("Authorization"))
	if !ok || user == "" || pass == "" {
		writeJSON(w, httpUnauthorized, map[string]any{"reason": "invalid_client", "error": "invalid_client"})
		return
	}
	s.mu.Lock()
	tok := s.accessToken
	exp := s.expiresIn
	scope := s.tokenScope
	s.mu.Unlock()
	writeJSON(w, httpOK, map[string]any{
		"access_token": tok,
		"token_type":   "bearer",
		"expires_in":   exp,
		"scope":        scope,
	})
}

func parseBasic(h string) (user, pass string, ok bool) {
	const p = "Basic "
	if !strings.HasPrefix(h, p) {
		return "", "", false
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(h[len(p):]))
	if err != nil {
		return "", "", false
	}
	parts := strings.SplitN(string(raw), ":", two)
	if len(parts) != two {
		return "", "", false
	}
	return parts[zero], parts[one], true
}

func (s *Server) handleAPI(w http.ResponseWriter, r *http.Request, path string, body []byte) {
	s.mu.Lock()
	failure := s.failures[path]
	if once := s.failOnce[path]; once != zero {
		failure = once
		delete(s.failOnce, path)
	}
	retryAfter := s.retryAfter[path]
	s.mu.Unlock()
	if failure != zero {
		if retryAfter != "" {
			w.Header().Set("Retry-After", retryAfter)
		}
		writeJSON(w, failure, map[string]any{"code": failure, "message": "Synthetic Zoom failure"})
		return
	}
	if !s.bearerOK(r) {
		writeJSON(w, httpUnauthorized, map[string]any{"code": httpUnauthorized, "message": "Invalid access token."})
		return
	}

	switch {
	case r.Method == http.MethodGet && path == "/users":
		s.mu.Lock()
		users := append([]map[string]any(nil), s.users...)
		s.mu.Unlock()
		writeJSON(w, httpOK, map[string]any{"users": users, "page_size": len(users), "total_records": len(users)})
		return

	case r.Method == http.MethodGet && strings.HasPrefix(path, "/phone/users/"):
		id := strings.TrimPrefix(path, "/phone/users/")
		s.mu.Lock()
		pu, ok := s.phoneUsers[id]
		s.mu.Unlock()
		if !ok {
			writeJSON(w, httpNotFound, map[string]any{"code": httpNotFound, "message": "Phone user not found."})
			return
		}
		writeJSON(w, httpOK, pu)
		return

	case r.Method == http.MethodGet && path == "/phone/call_history":
		// Zoom takes plain yyyy-mm-dd dates (Unified, live-verified) and caps the
		// window at about one month.
		from, errFrom := time.Parse(time.DateOnly, r.URL.Query().Get("from"))
		to, errTo := time.Parse(time.DateOnly, r.URL.Query().Get("to"))
		if errFrom != nil || errTo != nil || to.Before(from) || to.Sub(from) > maxCallHistoryWindow {
			writeJSON(w, httpBadRequest, map[string]any{"code": zoomInvalidParameter, "message": "Invalid date range."})
			return
		}
		s.mu.Lock()
		var rows []CallHistoryEntry
		for _, row := range s.callHistory {
			day, err := time.Parse(time.DateOnly, strings.SplitN(row.StartTime, "T", two)[zero])
			if err == nil && (day.Before(from) || day.After(to)) {
				continue
			}
			rows = append(rows, row)
		}
		s.mu.Unlock()
		start, _ := strconv.Atoi(r.URL.Query().Get("next_page_token"))
		size, _ := strconv.Atoi(r.URL.Query().Get("page_size"))
		s.mu.Lock()
		forcedSize := s.callHistoryPageSize
		s.mu.Unlock()
		if forcedSize > zero {
			size = forcedSize
		}
		if size <= zero {
			size = len(rows)
		}
		if start < zero || start > len(rows) {
			http.Error(w, "invalid page", httpBadRequest)
			return
		}
		end := min(start+size, len(rows))
		next := ""
		if end < len(rows) {
			next = strconv.Itoa(end)
		}
		writeJSON(w, httpOK, map[string]any{"call_logs": rows[start:end], "page_size": size, "next_page_token": next, "total_records": len(rows)})
		return

	case r.Method == http.MethodGet && strings.HasPrefix(path, "/phone/voice_mails/"):
		id := strings.TrimPrefix(path, "/phone/voice_mails/")
		s.mu.Lock()
		vm, ok := s.voicemails[id]
		s.mu.Unlock()
		if !ok {
			writeJSON(w, httpNotFound, map[string]any{"code": httpNotFound, "message": "Voicemail does not exist."})
			return
		}
		out := map[string]any{
			"id":           id,
			"download_url": vm.DownloadURL,
			"file_url":     vm.DownloadURL,
			"transcription": map[string]any{
				"status":  vm.Status,
				"content": vm.Content,
			},
		}
		writeJSON(w, httpOK, out)
		return

	case r.Method == http.MethodGet && strings.HasPrefix(path, "/phone/recording_transcript/download/"):
		id := strings.TrimPrefix(path, "/phone/recording_transcript/download/")
		s.mu.Lock()
		code, refuse := s.refuseTX[id]
		text, has := s.transcripts[id]
		s.mu.Unlock()
		if refuse {
			writeJSON(w, httpForbidden, map[string]any{
				"code":    code,
				"message": "Admin has disabled this transcription",
			})
			return
		}
		if !has {
			writeJSON(w, httpNotFound, map[string]any{"code": httpNotFound, "message": "Transcript not found."})
			return
		}
		w.Header().Set("Content-Type", "text/vtt; charset=utf-8")
		w.WriteHeader(httpOK)
		_, _ = w.Write([]byte(text))
		return

	case r.Method == http.MethodGet && path == "/phone/recordings":
		s.mu.Lock()
		recs := append([]Recording(nil), s.recordings...)
		s.mu.Unlock()
		writeJSON(w, httpOK, map[string]any{"recordings": recs, "total_records": len(recs)})
		return

	case r.Method == http.MethodGet && path == "/meetings/meeting_summaries":
		s.mu.Lock()
		list := make([]MeetingSummary, zero, len(s.summaries))
		for _, sum := range s.summaries {
			list = append(list, sum)
		}
		s.mu.Unlock()
		writeJSON(w, httpOK, map[string]any{"summaries": list, "page_size": len(list)})
		return

	case r.Method == http.MethodGet && strings.HasSuffix(path, "/meeting_summary"):
		uuid, ok := meetingUUIDFromPath(path, "/meeting_summary")
		if !ok {
			writeJSON(w, httpBadRequest, map[string]any{"code": zoomInvalidParameter, "message": "Invalid meeting id."})
			return
		}
		s.mu.Lock()
		sum, ok := s.summaries[uuid]
		s.mu.Unlock()
		if !ok {
			writeJSON(w, httpNotFound, map[string]any{"code": httpNotFound, "message": "Meeting summary not found."})
			return
		}
		writeJSON(w, httpOK, sum)
		return

	case r.Method == http.MethodGet && strings.HasSuffix(path, "/recordings") && strings.HasPrefix(path, "/meetings/"):
		uuid, ok := meetingUUIDFromPath(path, "/recordings")
		if !ok {
			writeJSON(w, httpBadRequest, map[string]any{"code": zoomInvalidParameter, "message": "Invalid meeting id."})
			return
		}
		s.mu.Lock()
		files, ok := s.meetingRecs[uuid]
		s.mu.Unlock()
		if !ok {
			writeJSON(w, httpNotFound, map[string]any{"code": httpNotFound, "message": "Meeting recordings not found."})
			return
		}
		writeJSON(w, httpOK, map[string]any{"uuid": uuid, "recording_files": files})
		return

	case r.Method == http.MethodPost && strings.HasPrefix(path, "/users/") && strings.HasSuffix(path, "/meetings"):
		userID := strings.TrimSuffix(strings.TrimPrefix(path, "/users/"), "/meetings")
		s.mu.Lock()
		mc, ok := s.creates[userID]
		s.mu.Unlock()
		if !ok {
			mc = meetingCreate{
				MeetingID: "9001002003",
				JoinURL:   "https://example-law.test/j/9001002003",
			}
		}
		_ = body
		writeJSON(w, httpCreated, map[string]any{
			"id":       json.Number(mc.MeetingID),
			"join_url": mc.JoinURL,
		})
		return

	case r.Method == http.MethodGet && path == "/phone/numbers":
		s.handlePhoneNumbers(w, r)
		return

	case r.Method == http.MethodPost && path == "/phone/sms/messages":
		s.handleSendSMS(w, body)
		return

	case r.Method == http.MethodGet && strings.HasPrefix(path, "/download/"):
		s.mu.Lock()
		b, ok := s.audio[path]
		ct := s.contentTypes[path]
		s.mu.Unlock()
		if !ok {
			http.NotFound(w, r)
			return
		}
		if ct == "" {
			ct = "audio/wav"
		}
		w.Header().Set("Content-Type", ct)
		w.WriteHeader(httpOK)
		_, _ = w.Write(b)
		return
	}

	writeJSON(w, httpNotFound, map[string]any{
		"code":    httpNotFound,
		"message": "fakezoom does not serve " + r.Method + " /v2" + path,
	})
}

func (s *Server) bearerOK(r *http.Request) bool {
	h := r.Header.Get("Authorization")
	const p = "Bearer "
	if !strings.HasPrefix(h, p) {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return strings.TrimSpace(h[len(p):]) == s.accessToken
}

// meetingUUIDFromPath pulls the meeting uuid from /meetings/{uuid}/{suffix}.
// path is the request path after the server's own decoding, so a correctly
// double-encoded uuid still reads as one encodeURIComponent layer here. Zoom
// answers 400 "Invalid meeting id" to a uuid encoded once or with a bare '+'
// (Unified recon 2026-06-19), so anything else is refused.
func meetingUUIDFromPath(path, suffix string) (string, bool) {
	once := strings.TrimSuffix(strings.TrimPrefix(path, "/meetings/"), suffix)
	uuid, err := url.PathUnescape(once)
	if err != nil || uuid == "" || EncodeURIComponent(uuid) != once {
		return "", false
	}
	return uuid, true
}

// EncodeURIComponent is JavaScript's encodeURIComponent for a meeting uuid.
func EncodeURIComponent(s string) string {
	return strings.ReplaceAll(url.QueryEscape(s), "+", "%20")
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// SetCallHistoryPageSize forces multiple pages even for a small synthetic fixture.
func (s *Server) SetCallHistoryPageSize(size int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.callHistoryPageSize = size
}

// Fail scripts an API failure; status zero clears it.
func (s *Server) Fail(path string, status int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.failures[path] = status
}

// FailOnce scripts one API failure before normal behavior resumes.
func (s *Server) FailOnce(path string, status int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.failOnce[path] = status
}

// RetryAfter adds a Retry-After header (seconds) to scripted failures on path.
func (s *Server) RetryAfter(path, seconds string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.retryAfter[path] = seconds
}
