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
	"strconv"
	"strings"
	"time"
)

// zoomCreds are S2S OAuth credentials used for Zoom API calls.
type zoomCreds struct {
	AccountID     string
	ClientID      string
	ClientSecret  string
	WebhookSecret string
}

// settingsSnapshotKey keeps a worker pass's immutable settings available to its
// OAuth refresh; unrelated requests always read current settings from the core.
type settingsSnapshotKey struct{}

func (s *Server) loadSettingsMap(ctx context.Context) (map[string]string, error) {
	if settings, ok := ctx.Value(settingsSnapshotKey{}).(map[string]string); ok {
		return settings, nil
	}
	var rows []struct {
		Key   string `json:"key"`
		Value string `json:"value"`
	}
	if err := s.call(ctx, http.MethodGet, "/api/v1/modules/"+ID+"/settings", "", nil, &rows); err != nil {
		return nil, err
	}
	out := map[string]string{}
	for _, r := range rows {
		out[r.Key] = r.Value
	}
	return out, nil
}

func (s *Server) creds(ctx context.Context) (zoomCreds, error) {
	m, err := s.loadSettingsMap(ctx)
	if err != nil {
		return zoomCreds{}, err
	}
	return zoomCreds{
		AccountID:     m["zoom_account_id"],
		ClientID:      m["zoom_client_id"],
		ClientSecret:  m["zoom_client_secret"],
		WebhookSecret: m["zoom_webhook_secret"],
	}, nil
}

func (s *Server) webhookSecret(ctx context.Context) (string, error) {
	c, err := s.creds(ctx)
	return c.WebhookSecret, err
}

// Token returns a valid Zoom S2S access token, refreshing when near expiry.
func (s *Server) Token(ctx context.Context) (string, error) {
	s.tokenMu.Lock()
	defer s.tokenMu.Unlock()
	if s.token != "" && s.now().Before(s.expiry.Add(-time.Duration(tokenRefreshSkewSeconds)*second)) {
		return s.token, nil
	}
	c, err := s.creds(ctx)
	if err != nil {
		return "", err
	}
	if c.AccountID == "" || c.ClientID == "" || c.ClientSecret == "" {
		return "", fmt.Errorf("zoom credentials are not configured")
	}
	u := strings.TrimRight(s.c.ZoomOAuthBase, "/") + "/oauth/token?grant_type=account_credentials&account_id=" + url.QueryEscape(c.AccountID)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, nil)
	if err != nil {
		return "", err
	}
	basic := base64.StdEncoding.EncodeToString([]byte(c.ClientID + ":" + c.ClientSecret))
	req.Header.Set("Authorization", "Basic "+basic)
	resp, err := s.c.HTTP.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	body, readErr := readBounded(resp.Body, int64(maxBodyBytes))
	if readErr != nil {
		return "", readErr
	}
	if resp.StatusCode != httpOK {
		return "", &zoomAPIError{Status: resp.StatusCode, Body: body}
	}
	var tok struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int    `json:"expires_in"`
	}
	if err := json.Unmarshal(body, &tok); err != nil || tok.AccessToken == "" {
		return "", fmt.Errorf("zoom token: unreadable response")
	}
	s.token = tok.AccessToken
	exp := tok.ExpiresIn
	if exp < one {
		exp = sixty * sixty
	}
	s.expiry = s.now().Add(time.Duration(exp) * second)
	return s.token, nil
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}

func (s *Server) zoomDo(ctx context.Context, method, apiPath string, body []byte) (*http.Response, []byte, error) {
	var lastErr error
	for attempt := zero; attempt <= maxHTTPRetries; attempt++ {
		tok, err := s.Token(ctx)
		if err != nil {
			return nil, nil, err
		}
		u := strings.TrimRight(s.c.ZoomAPIBase, "/") + apiPath
		var rd io.Reader
		if body != nil {
			rd = bytes.NewReader(body)
		}
		req, err := http.NewRequestWithContext(ctx, method, u, rd)
		if err != nil {
			return nil, nil, err
		}
		req.Header.Set("Authorization", "Bearer "+tok)
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		resp, err := s.c.HTTP.Do(req)
		if err != nil {
			return nil, nil, err
		}
		raw, readErr := readBounded(resp.Body, int64(maxBodyBytes))
		_ = resp.Body.Close()
		if readErr != nil {
			return nil, nil, readErr
		}
		if resp.StatusCode == httpUnauthorized && attempt == zero {
			s.tokenMu.Lock()
			s.token = ""
			s.tokenMu.Unlock()
			lastErr = fmt.Errorf("zoom unauthorized")
			continue
		}
		if resp.StatusCode == httpTooMany && attempt < maxHTTPRetries {
			// Honor Retry-After, else back off exponentially (Unified's zoomFetch).
			wait := time.Duration(one<<attempt) * second
			if n, err := strconv.Atoi(strings.TrimSpace(resp.Header.Get("Retry-After"))); err == nil && n > zero {
				wait = time.Duration(n) * second
			}
			timer := time.NewTimer(wait)
			select {
			case <-ctx.Done():
				timer.Stop()
				return nil, nil, ctx.Err()
			case <-timer.C:
			}
			lastErr = &zoomAPIError{Status: resp.StatusCode, Body: raw}
			continue
		}
		return resp, raw, nil
	}
	return nil, nil, lastErr
}

func (s *Server) zoomJSON(ctx context.Context, method, apiPath string, body any, out any) error {
	var payload []byte
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		payload = b
	}
	resp, raw, err := s.zoomDo(ctx, method, apiPath, payload)
	if err != nil {
		return err
	}
	if resp.StatusCode < httpOK || resp.StatusCode >= three*hundred {
		return &zoomAPIError{Status: resp.StatusCode, Body: raw}
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(raw, out)
}

type zoomAPIError struct {
	Status int
	Body   []byte
	// Record is Zoom's answer as a carrier record, kept only for a text send.
	Record *carrierRecord
}

func (e *zoomAPIError) Error() string {
	return fmt.Sprintf("Zoom returned HTTP %d", e.Status)
}

func (e *zoomAPIError) code() int {
	var p struct {
		Code int `json:"code"`
	}
	_ = json.Unmarshal(e.Body, &p)
	return p.Code
}

// VoicemailDetail is Zoom Phone voice_mails/{id}.
type VoicemailDetail struct {
	ID            string `json:"id"`
	DownloadURL   string `json:"download_url"`
	FileURL       string `json:"file_url"`
	Transcription struct {
		Status  int    `json:"status"`
		Content string `json:"content"`
	} `json:"transcription"`
}

// GetVoicemail fetches one voicemail detail.
func (s *Server) GetVoicemail(ctx context.Context, id string) (VoicemailDetail, error) {
	var out VoicemailDetail
	err := s.zoomJSON(ctx, http.MethodGet, "/phone/voice_mails/"+url.PathEscape(id), nil, &out)
	return out, err
}

// GetRecordingTranscript downloads a phone recording transcript body.
func (s *Server) GetRecordingTranscript(ctx context.Context, recordingID string) (text, contentType string, err error) {
	resp, raw, err := s.zoomDo(ctx, http.MethodGet, "/phone/recording_transcript/download/"+url.PathEscape(recordingID), nil /* no body */)
	if err != nil {
		return "", "", err
	}
	if resp.StatusCode < httpOK || resp.StatusCode >= three*hundred {
		return "", "", &zoomAPIError{Status: resp.StatusCode, Body: raw}
	}
	ct := resp.Header.Get("Content-Type")
	if i := strings.Index(ct, ";"); i >= zero {
		ct = strings.TrimSpace(ct[:i])
	}
	if ct == "" {
		ct = "text/plain"
	}
	return string(raw), ct, nil
}

// CreateMeeting makes a Zoom meeting for the host and returns join_url and id.
func (s *Server) CreateMeeting(ctx context.Context, hostUserID, topic, start string, durationMinutes int) (joinURL, meetingID string, err error) {
	at, err := time.Parse(time.RFC3339, start)
	if err != nil {
		return "", "", errInput("start must be RFC 3339")
	}
	body := map[string]any{
		"topic": topic,
		"type":  two, // scheduled
		// Zoom reads yyyy-MM-ddTHH:mm:ssZ as GMT; an offset form is not one it lists.
		"start_time": at.UTC().Format("2006-01-02T15:04:05Z"),
		"duration":   durationMinutes,
	}
	var out struct {
		ID      json.Number `json:"id"`
		JoinURL string      `json:"join_url"`
	}
	if err := s.zoomJSON(ctx, http.MethodPost, "/users/"+url.PathEscape(hostUserID)+"/meetings", body, &out); err != nil {
		return "", "", err
	}
	id, err := out.ID.Int64()
	if err != nil {
		return "", "", err
	}
	return out.JoinURL, strconv.FormatInt(id, ten), nil
}

// ListCallHistory returns every call_history row whose start falls in [from, to].
// Zoom takes plain yyyy-mm-dd dates (Unified's backfill, live-verified) and caps
// one request at about a month, so the range is widened by a day on each side
// (Zoom reads dates in the account's zone), asked for in windows of at most
// callHistoryWindowDays, and filtered back to the exact instants. Rows keep
// Zoom's own field names; zoom.CallHistoryEvent maps them.
func (s *Server) ListCallHistory(ctx context.Context, from, to time.Time) ([]map[string]any, error) {
	day := time.Duration(hoursPerDay)
	first := from.UTC().Truncate(day).Add(-day)
	last := to.UTC().Truncate(day).Add(day)
	var rows []map[string]any
	seenRow := map[string]bool{}
	for start := first; !start.After(last); {
		end := start.Add(time.Duration(callHistoryWindowDays-one) * day)
		if end.After(last) {
			end = last
		}
		q := url.Values{}
		q.Set("from", start.Format(time.DateOnly))
		q.Set("to", end.Format(time.DateOnly))
		q.Set("page_size", strconv.Itoa(callHistoryPageSize))
		seen := map[string]bool{}
		for {
			var out struct {
				CallLogs []map[string]any `json:"call_logs"`
				Next     string           `json:"next_page_token"`
			}
			if err := s.zoomJSON(ctx, http.MethodGet, "/phone/call_history?"+q.Encode(), nil, &out); err != nil {
				return nil, err
			}
			for _, row := range out.CallLogs {
				if !callHistoryInRange(row, from, to) {
					continue
				}
				key := fmt.Sprint(row["call_id"], "\x00", row["id"])
				if seenRow[key] {
					continue
				}
				seenRow[key] = true
				rows = append(rows, row)
			}
			if out.Next == "" {
				break
			}
			if seen[out.Next] {
				return nil, fmt.Errorf("Zoom repeated a pagination token")
			}
			seen[out.Next] = true
			q.Set("next_page_token", out.Next)
		}
		start = end.Add(day)
	}
	return rows, nil
}

// callHistoryInRange keeps a row whose start is inside [from, to]; a row whose
// start can't be read is kept, so a format change never drops a call.
func callHistoryInRange(row map[string]any, from, to time.Time) bool {
	raw, _ := row["start_time"].(string)
	if raw == "" {
		raw, _ = row["date_time"].(string)
	}
	at, err := time.Parse(time.RFC3339, raw)
	if err != nil {
		return true
	}
	return !at.Before(from) && !at.After(to)
}

// ZoomUser is one account user row for staff mapping.
type ZoomUser struct {
	ID          string `json:"id"`
	Email       string `json:"email"`
	FirstName   string `json:"first_name"`
	LastName    string `json:"last_name"`
	DisplayName string `json:"display_name"`
}

// ListUsers lists active Zoom users (paginated).
func (s *Server) ListUsers(ctx context.Context) ([]ZoomUser, error) {
	var all []ZoomUser
	pageToken := ""
	for {
		q := url.Values{"page_size": {strconv.Itoa(zoomUsersPageSize)}, "status": {"active"}}
		if pageToken != "" {
			q.Set("next_page_token", pageToken)
		}
		var page struct {
			Users         []ZoomUser `json:"users"`
			NextPageToken string     `json:"next_page_token"`
		}
		if err := s.zoomJSON(ctx, http.MethodGet, "/users?"+q.Encode(), nil, &page); err != nil {
			return nil, err
		}
		all = append(all, page.Users...)
		if page.NextPageToken == "" {
			return all, nil
		}
		pageToken = page.NextPageToken
	}
}

// Download resolves opaque references; provider URLs never cross a contract.
func (s *Server) Download(ctx context.Context, ref string) (string, []byte, error) {
	if !(strings.HasPrefix(ref, "voicemail:") || strings.HasPrefix(ref, "recording:") || strings.HasPrefix(ref, "mtg-rec:")) {
		return "", nil, errInput("unknown artifact reference")
	}
	if strings.TrimSpace(strings.SplitN(ref, ":", two)[one]) == "" {
		return "", nil, errInput("empty artifact identifier")
	}
	if s.c.DB != nil {
		var location string
		err := s.c.DB.QueryRowContext(ctx, `SELECT download_url FROM artifact_locations WHERE ref=$1`, ref).Scan(&location)
		if err == nil {
			return s.downloadURL(ctx, location)
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return "", nil, err
		}
	}
	switch {
	case strings.HasPrefix(ref, "voicemail:"):
		return s.downloadVoicemail(ctx, strings.TrimPrefix(ref, "voicemail:"))
	case strings.HasPrefix(ref, "mtg-rec:"):
		rest := strings.TrimPrefix(ref, "mtg-rec:")
		i := strings.LastIndex(rest, ":")
		if i <= zero || i == len(rest)-one {
			return "", nil, errInput("invalid meeting artifact reference")
		}
		return s.downloadMeetingRecordingFile(ctx, rest[:i], rest[i+one:])
	default:
		return "", nil, &operationError{Code: "not_found", Message: "The recording reference is not stored. Wait for its recording event."}
	}
}

func (s *Server) downloadVoicemail(ctx context.Context, id string) (string, []byte, error) {
	vm, err := s.GetVoicemail(ctx, id)
	if err != nil {
		return "", nil, artifactError(err)
	}
	location := firstNonEmpty(vm.DownloadURL, vm.FileURL)
	if location == "" {
		return "", nil, &operationError{Code: "expired", Message: "The voicemail audio is no longer available."}
	}
	return s.downloadURL(ctx, location)
}

// readBounded always checks the extra byte; overflow never returns partial data.
func readBounded(r io.Reader, limit int64) ([]byte, error) {
	if limit < int64(zero) {
		return nil, fmt.Errorf("invalid response limit")
	}
	b, err := io.ReadAll(io.LimitReader(r, limit+int64(one)))
	if err != nil {
		return nil, err
	}
	if int64(len(b)) > limit {
		return nil, &operationError{Code: "too_large", Message: "The artifact exceeds the core contract size limit."}
	}
	return b, nil
}

func artifactError(err error) error {
	var ze *zoomAPIError
	if errors.As(err, &ze) && (ze.Status == http.StatusNotFound || ze.Status == http.StatusGone) {
		return &operationError{Code: "expired", Message: "Zoom no longer has this artifact."}
	}
	return err
}

func (s *Server) downloadHostAllowed(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.User != nil || u.Host == "" {
		return false
	}
	if s.c.DownloadOrigins == nil {
		host := strings.ToLower(u.Hostname())
		return u.Scheme == "https" && (u.Port() == "" || u.Port() == "443") && (host == "zoom.us" || strings.HasSuffix(host, ".zoom.us"))
	}
	for _, base := range s.c.DownloadOrigins {
		b, e := url.Parse(base)
		if e == nil && u.Scheme == b.Scheme && strings.EqualFold(u.Host, b.Host) {
			return true
		}
	}
	return false
}

// contractCallMaxBytes reads the current core limit with the module service principal.
func (s *Server) contractCallMaxBytes(ctx context.Context) (int64, error) {
	var setting struct {
		Value string `json:"value"`
	}
	if err := s.call(ctx, http.MethodGet, "/api/v1/settings/modules.contract_call_max_bytes", "", nil, &setting); err != nil {
		return int64(zero), err
	}
	limit, err := strconv.ParseInt(setting.Value, ten, float64Bits)
	if err != nil || limit < int64(one) {
		return int64(zero), fmt.Errorf("core returned an invalid contract byte limit")
	}
	return limit, nil
}

// artifactByteLimit accounts for the entire JSON contract response and base64 growth.
func (s *Server) artifactByteLimit(ctx context.Context, ct string) (int64, error) {
	if s.c.ContractCallMaxBytes == nil {
		return int64(zero), fmt.Errorf("core contract byte limit reader is unavailable")
	}
	n, err := s.c.ContractCallMaxBytes(ctx)
	if err != nil {
		return int64(zero), err
	}
	empty, err := json.Marshal(contractOK(map[string]string{"content_type": ct, "bytes_base64": ""}))
	if err != nil {
		return int64(zero), err
	}
	available := n - int64(len(empty)) - int64(one) // JSON encoder's trailing newline.
	if available < int64(zero) {
		return int64(zero), &operationError{Code: "too_large", Message: "The core contract size limit is too small."}
	}
	return (available / int64(base64OutputBlock)) * int64(base64InputBlock), nil
}

func (s *Server) downloadURL(ctx context.Context, rawURL string) (string, []byte, error) {
	if !s.downloadHostAllowed(rawURL) {
		return "", nil, errInput("Zoom returned an untrusted artifact host")
	}
	// Read the core setting before fetching or authorizing a download.
	if _, err := s.artifactByteLimit(ctx, "application/octet-stream"); err != nil {
		return "", nil, err
	}
	tok, err := s.Token(ctx)
	if err != nil {
		return "", nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return "", nil, err
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	client := *s.c.HTTP
	originalRedirect := client.CheckRedirect
	client.CheckRedirect = func(next *http.Request, via []*http.Request) error {
		if !s.downloadHostAllowed(next.URL.String()) {
			return errInput("Zoom redirected to an untrusted artifact host")
		}
		if originalRedirect != nil {
			return originalRedirect(next, via)
		}
		if len(via) >= ten {
			return fmt.Errorf("too many redirects")
		}
		return nil
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < httpOK || resp.StatusCode >= three*hundred {
		return "", nil, artifactError(&zoomAPIError{Status: resp.StatusCode})
	}
	ct := resp.Header.Get("Content-Type")
	if i := strings.Index(ct, ";"); i >= zero {
		ct = strings.TrimSpace(ct[:i])
	}
	if ct == "" {
		ct = "application/octet-stream"
	}
	limit, err := s.artifactByteLimit(ctx, ct)
	if err != nil {
		return "", nil, err
	}
	body, err := readBounded(resp.Body, limit)
	if err != nil {
		return "", nil, err
	}
	return ct, body, nil
}

func (s *Server) downloadMeetingRecordingFile(ctx context.Context, meetingUUID, fileID string) (string, []byte, error) {
	enc := meetingPathUUID(meetingUUID)
	var listing struct {
		RecordingFiles []struct {
			ID          string `json:"id"`
			FileType    string `json:"file_type"`
			DownloadURL string `json:"download_url"`
		} `json:"recording_files"`
	}
	if err := s.zoomJSON(ctx, http.MethodGet, "/meetings/"+enc+"/recordings", nil, &listing); err != nil {
		return "", nil, artifactError(err)
	}
	for _, f := range listing.RecordingFiles {
		if f.ID == fileID || fileID == "" {
			if f.DownloadURL == "" {
				continue
			}
			return s.downloadURL(ctx, f.DownloadURL)
		}
	}
	return "", nil, &operationError{Code: "expired", Message: "The meeting recording is no longer available."}
}

// meetingPathUUID double-encodes a meeting uuid for a path segment, exactly as
// Unified's encodeURIComponent(encodeURIComponent(uuid)): Zoom answers 400
// "Invalid meeting id" when a uuid holding '/' or '+' is encoded once.
func meetingPathUUID(uuid string) string {
	return encodeURIComponent(encodeURIComponent(uuid))
}

func encodeURIComponent(s string) string {
	return strings.ReplaceAll(url.QueryEscape(s), "+", "%20")
}

// MeetingSummaryDetail is the AI Companion summary detail Zoom returns.
type MeetingSummaryDetail struct {
	SummaryOverview string `json:"summary_overview"`
	SummaryDetails  []struct {
		Label   string `json:"label"`
		Summary string `json:"summary"`
	} `json:"summary_details"`
	NextSteps      []string `json:"next_steps"`
	SummaryContent string   `json:"summary_content"`
}

// GetMeetingSummary fetches the AI Companion summary for a meeting uuid and
// composes its text as Unified's composeMeetingSummaryBody does.
func (s *Server) GetMeetingSummary(ctx context.Context, meetingUUID string) (string, error) {
	enc := meetingPathUUID(meetingUUID)
	var sum MeetingSummaryDetail
	if err := s.zoomJSON(ctx, http.MethodGet, "/meetings/"+enc+"/meeting_summary", nil, &sum); err != nil {
		return "", err
	}
	return composeMeetingSummary(sum), nil
}

// composeMeetingSummary is the overview, then each labeled section, then the
// next steps, joined by blank lines; the raw summary_content only when nothing
// structured is present (Unified's composeMeetingSummaryBody).
func composeMeetingSummary(d MeetingSummaryDetail) string {
	var parts []string
	if overview := strings.TrimSpace(d.SummaryOverview); overview != "" {
		parts = append(parts, overview)
	}
	for _, section := range d.SummaryDetails {
		label := strings.TrimSpace(section.Label)
		text := strings.TrimSpace(section.Summary)
		switch {
		case text == "":
		case label != "":
			parts = append(parts, label+":\n"+text)
		default:
			parts = append(parts, text)
		}
	}
	var steps []string
	for _, step := range d.NextSteps {
		if step = strings.TrimSpace(step); step != "" {
			steps = append(steps, "- "+step)
		}
	}
	if len(steps) > zero {
		parts = append(parts, "Next steps:\n"+strings.Join(steps, "\n"))
	}
	if len(parts) == zero {
		if content := strings.TrimSpace(d.SummaryContent); content != "" {
			parts = append(parts, content)
		}
	}
	return strings.TrimSpace(strings.Join(parts, "\n\n"))
}

// GetMeetingTranscript fetches a cloud-recording TRANSCRIPT for a meeting uuid.
func (s *Server) GetMeetingTranscript(ctx context.Context, meetingUUID string) (text, contentType string, err error) {
	enc := meetingPathUUID(meetingUUID)
	var listing struct {
		RecordingFiles []struct {
			FileType    string `json:"file_type"`
			DownloadURL string `json:"download_url"`
		} `json:"recording_files"`
	}
	if err := s.zoomJSON(ctx, http.MethodGet, "/meetings/"+enc+"/recordings", nil, &listing); err != nil {
		return "", "", err
	}
	for _, f := range listing.RecordingFiles {
		if strings.EqualFold(f.FileType, "TRANSCRIPT") && f.DownloadURL != "" {
			ct, body, err := s.downloadURL(ctx, f.DownloadURL)
			return string(body), ct, err
		}
	}
	return "", "", errTranscriptMissing
}

var errTranscriptMissing = errors.New("Zoom has no TRANSCRIPT recording file")
