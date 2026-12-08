package fakezoom

import (
	"encoding/base64"
	"encoding/json"
	"github.com/google/uuid"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
)

func TestOAuthToken(t *testing.T) {
	s := Start(t, Config{TokenExpiresIn: 7200})
	s.RecordRequests()
	c := s.Client()

	basic := base64.StdEncoding.EncodeToString([]byte(uuid.NewString() + ":" + uuid.NewString()))
	u := s.URL + "/oauth/token?grant_type=account_credentials&account_id=acct-example-law"
	req, err := http.NewRequest(http.MethodPost, u, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Basic "+basic)
	res, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != httpOK {
		t.Fatalf("status %d", res.StatusCode)
	}
	var body map[string]any
	if err := json.NewDecoder(res.Body).Decode(&body); err != nil {
		t.Fatal(err)
	}
	if body["access_token"] == "" || body["expires_in"] != float64(7200) || body["scope"] == "" {
		t.Fatal("token response incomplete")
	}
	reqs := s.Requests()
	if len(reqs) != one {
		t.Fatalf("recorded %d requests", len(reqs))
	}
	if reqs[zero].Path != "/oauth/token" {
		t.Fatalf("path %s", reqs[zero].Path)
	}
}

func TestUsersAndPhoneUser(t *testing.T) {
	s := Start(t, Config{TokenExpiresIn: 3600})
	c := s.Client()
	tok := token(t, s, c)

	res := getJSON(t, c, tok, s.URL+"/v2/users")
	users, _ := res["users"].([]any)
	if len(users) < one {
		t.Fatalf("want users, got %#v", res)
	}

	pu := getJSON(t, c, tok, s.URL+"/v2/phone/users/zu_jordan_testwell")
	if pu["id"] != "zpu_jordan" {
		t.Fatalf("phone user %#v", pu)
	}
}

func TestCallHistoryAndRecordings(t *testing.T) {
	s := Start(t, Config{TokenExpiresIn: 3600})
	s.AddCallHistory(CallHistoryEntry{
		ID: "ch-1", CallID: "call-1", Direction: "inbound", CallResult: "Call connected",
		CalleeDIDNumber: "+15555550101", StartTime: "2026-11-19T14:00:00Z", Duration: sixty,
	})
	s.AddCallHistory(CallHistoryEntry{ID: "ch-2", CallID: "call-2", StartTime: "2026-12-25T14:00:00Z"})
	s.AddRecording(Recording{ID: "rec-1", CallID: "call-1"})
	c := s.Client()
	tok := token(t, s, c)

	for _, bad := range []string{"", "?from=2026-11-19T00:00:00Z&to=2026-11-20T00:00:00Z", "?from=2026-10-01&to=2026-11-20"} {
		req, _ := http.NewRequest(http.MethodGet, s.URL+"/v2/phone/call_history"+bad, nil)
		req.Header.Set("Authorization", "Bearer "+tok)
		res, err := c.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode != httpBadRequest {
			t.Fatalf("call_history%s = %d, want 400", bad, res.StatusCode)
		}
	}
	hist := getJSON(t, c, tok, s.URL+"/v2/phone/call_history?from=2026-11-01&to=2026-11-30")
	logs, _ := hist["call_logs"].([]any)
	if len(logs) != one {
		t.Fatalf("call_history %#v", hist)
	}
	row, _ := logs[zero].(map[string]any)
	if row["caller_did_number"] != syntheticCallerE164 || row["call_result"] != "Call connected" {
		t.Fatalf("caller_number %#v", row)
	}

	recs := getJSON(t, c, tok, s.URL+"/v2/phone/recordings")
	list, _ := recs["recordings"].([]any)
	if len(list) != one {
		t.Fatalf("recordings %#v", recs)
	}
	r0, _ := list[zero].(map[string]any)
	dl, _ := r0["download_url"].(string)
	audio := getBytes(t, c, tok, dl)
	if len(audio) == zero || !strings.Contains(string(audio), "fake-recording-audio") {
		t.Fatalf("audio %q", audio)
	}
}

func TestVoicemailStatuses(t *testing.T) {
	s := Start(t, Config{TokenExpiresIn: 3600})
	s.SetVoicemail("vm-ready", transcriptionReady, "Avery Sample left a message about Sample v. Placeholder.", "")
	s.SetVoicemail("vm-pending", 17, "", "")
	s.SetVoicemail("vm-none", transcriptionNone, "", "")
	c := s.Client()
	tok := token(t, s, c)

	ready := getJSON(t, c, tok, s.URL+"/v2/phone/voice_mails/vm-ready")
	tr, _ := ready["transcription"].(map[string]any)
	if int(tr["status"].(float64)) != transcriptionReady || tr["content"] == "" {
		t.Fatalf("ready %#v", ready)
	}
	dl, _ := ready["download_url"].(string)
	if getBytes(t, c, tok, dl) == nil {
		t.Fatal("missing voicemail audio")
	}

	pending := getJSON(t, c, tok, s.URL+"/v2/phone/voice_mails/vm-pending")
	ptr, _ := pending["transcription"].(map[string]any)
	if int(ptr["status"].(float64)) != 17 {
		t.Fatalf("pending %#v", pending)
	}

	none := getJSON(t, c, tok, s.URL+"/v2/phone/voice_mails/vm-none")
	ntr, _ := none["transcription"].(map[string]any)
	if int(ntr["status"].(float64)) != transcriptionNone {
		t.Fatalf("none %#v", none)
	}
}

func TestRefuseRecordingTranscript(t *testing.T) {
	s := Start(t, Config{TokenExpiresIn: 3600})
	s.RefuseRecordingTranscript("rec-refused", zoomTranscriptDisabled)
	s.SetRecordingTranscript("rec-ok", "WEBVTT\n\n00:00.000 --> 00:01.000\nHello Avery Sample\n")
	c := s.Client()
	tok := token(t, s, c)

	req, _ := http.NewRequest(http.MethodGet, s.URL+"/v2/phone/recording_transcript/download/rec-refused", nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	res, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != httpForbidden {
		t.Fatalf("status %d", res.StatusCode)
	}
	var errBody map[string]any
	_ = json.NewDecoder(res.Body).Decode(&errBody)
	if int(errBody["code"].(float64)) != zoomTranscriptDisabled {
		t.Fatalf("code %#v", errBody)
	}

	okReq, _ := http.NewRequest(http.MethodGet, s.URL+"/v2/phone/recording_transcript/download/rec-ok", nil)
	okReq.Header.Set("Authorization", "Bearer "+tok)
	okRes, err := c.Do(okReq)
	if err != nil {
		t.Fatal(err)
	}
	defer okRes.Body.Close()
	b, _ := io.ReadAll(okRes.Body)
	if okRes.StatusCode != httpOK || !strings.Contains(string(b), "Avery Sample") {
		t.Fatalf("transcript %d %q", okRes.StatusCode, b)
	}
}

func TestMeetingSummaryDoubleEncodedUUID(t *testing.T) {
	s := Start(t, Config{TokenExpiresIn: 3600})
	rawUUID := "2OqAXA/LQU+XUmz7abc=="
	s.SetMeetingSummary(MeetingSummary{
		MeetingUUID:     rawUUID,
		MeetingTopic:    "Sample v. Placeholder consult",
		SummaryOverview: "Discussed Avery Sample matter 2026-0001.",
	})
	s.SetMeetingRecordings(rawUUID, []MeetingRecordingFile{
		{ID: "mf-1", FileType: "M4A", DownloadURL: s.URL + "/v2/download/recording/mf-1"},
		{ID: "mf-t", FileType: "TRANSCRIPT", DownloadURL: s.URL + "/v2/download/transcript/mf-t"},
	})
	s.SetAudio("recording", "mf-1", []byte("fake-m4a"))
	s.SetAudio("transcript", "mf-t", []byte("WEBVTT\n"))

	c := s.Client()
	tok := token(t, s, c)

	once := url.PathEscape(url.PathEscape(rawUUID))
	req, _ := http.NewRequest(http.MethodGet, s.URL+"/v2/meetings/"+once+"/meeting_summary", nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	res, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != httpBadRequest {
		t.Fatalf("a uuid with a bare '+' = %d, want 400", res.StatusCode)
	}
	enc := EncodeURIComponent(EncodeURIComponent(rawUUID))
	sum := getJSON(t, c, tok, s.URL+"/v2/meetings/"+enc+"/meeting_summary")
	if sum["summary_overview"] == nil {
		t.Fatalf("summary %#v", sum)
	}

	list := getJSON(t, c, tok, s.URL+"/v2/meetings/meeting_summaries?from=2026-01-01&to=2026-12-31")
	sums, _ := list["summaries"].([]any)
	if len(sums) != one {
		t.Fatalf("summaries %#v", list)
	}

	recs := getJSON(t, c, tok, s.URL+"/v2/meetings/"+enc+"/recordings")
	files, _ := recs["recording_files"].([]any)
	if len(files) != two {
		t.Fatalf("recording_files %#v", recs)
	}
}

func TestCreateMeeting(t *testing.T) {
	s := Start(t, Config{TokenExpiresIn: 3600})
	s.SetMeeting("zu_jordan_testwell", "https://example-law.test/j/5551002003", "5551002003")
	c := s.Client()
	tok := token(t, s, c)

	req, _ := http.NewRequest(http.MethodPost, s.URL+"/v2/users/zu_jordan_testwell/meetings", strings.NewReader(`{"topic":"Sample v. Placeholder"}`))
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Content-Type", "application/json")
	res, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != httpCreated {
		t.Fatalf("status %d", res.StatusCode)
	}
	var body map[string]any
	_ = json.NewDecoder(res.Body).Decode(&body)
	if body["id"] != float64(5551002003) || body["join_url"] == "" {
		t.Fatalf("create %#v", body)
	}
}

func TestClientRefusesForeignHosts(t *testing.T) {
	s := Start(t, Config{TokenExpiresIn: 3600})
	c := s.Client()

	_, err := c.Get("https://zoom.us/oauth/token")
	if err == nil {
		t.Fatal("expected refuse zoom.us")
	}
	if !strings.Contains(err.Error(), "refuse host") {
		t.Fatalf("error %v", err)
	}

	_, err = c.Get("https://api.zoom.us/v2/users")
	if err == nil {
		t.Fatal("expected refuse api.zoom.us")
	}

	// Same port, localhost twin of 127.0.0.1 must be allowed when the fake is on 127.0.0.1.
	u, err := url.Parse(s.URL)
	if err != nil {
		t.Fatal(err)
	}
	host, port, _ := splitLast(u.Host)
	if host == "127.0.0.1" {
		twin := "http://localhost:" + port + "/v2/users"
		tok := token(t, s, c)
		req, _ := http.NewRequest(http.MethodGet, twin, nil)
		req.Header.Set("Authorization", "Bearer "+tok)
		res, err := c.Do(req)
		if err != nil {
			t.Fatalf("localhost twin: %v", err)
		}
		res.Body.Close()
		if res.StatusCode != httpOK {
			t.Fatalf("localhost twin status %d", res.StatusCode)
		}
	}
}

func splitLast(hostport string) (host, port string, ok bool) {
	i := strings.LastIndex(hostport, ":")
	if i < zero {
		return hostport, "", false
	}
	return hostport[:i], hostport[i+1:], true
}

func token(t *testing.T, s *Server, c *http.Client) string {
	t.Helper()
	basic := base64.StdEncoding.EncodeToString([]byte(uuid.NewString() + ":" + uuid.NewString()))
	u := s.URL + "/oauth/token?grant_type=account_credentials&account_id=acct"
	req, _ := http.NewRequest(http.MethodPost, u, nil)
	req.Header.Set("Authorization", "Basic "+basic)
	res, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	var body map[string]any
	_ = json.NewDecoder(res.Body).Decode(&body)
	tok, _ := body["access_token"].(string)
	if tok == "" {
		t.Fatal("no access_token")
	}
	return tok
}

func getJSON(t *testing.T, c *http.Client, tok, rawURL string) map[string]any {
	t.Helper()
	req, _ := http.NewRequest(http.MethodGet, rawURL, nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	res, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != httpOK {
		b, _ := io.ReadAll(res.Body)
		t.Fatalf("%s → %d %s", rawURL, res.StatusCode, b)
	}
	var body map[string]any
	if err := json.NewDecoder(res.Body).Decode(&body); err != nil {
		t.Fatal(err)
	}
	return body
}

func getBytes(t *testing.T, c *http.Client, tok, rawURL string) []byte {
	t.Helper()
	req, _ := http.NewRequest(http.MethodGet, rawURL, nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	res, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	if res.StatusCode != httpOK {
		t.Fatalf("%s → %d %s", rawURL, res.StatusCode, b)
	}
	return b
}
