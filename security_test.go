package phonezoom

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
)

func TestDownloadRejectsURLBeforeAuthorization(t *testing.T) {
	requests := 0
	srv := New(Config{HTTP: &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) { requests++; return nil, errors.New("unexpected request") })}})
	_, _, err := srv.Download(context.Background(), "https://evil.example/x")
	var input *inputErr
	if !errors.As(err, &input) || requests != 0 {
		t.Fatalf("untrusted ref caused %d requests (%v)", requests, err)
	}
	_, _, err = srv.downloadURL(context.Background(), "https://evil.example/x")
	if !errors.As(err, &input) || requests != 0 {
		t.Fatal("untrusted download authorized")
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestDownloadRejectsCrossHostRedirect(t *testing.T) {
	escaped := false
	evil := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { escaped = true; t.Error("request escaped trusted host") }))
	defer evil.Close()
	trusted := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, evil.URL, http.StatusFound) }))
	defer trusted.Close()
	srv := New(Config{ZoomAPIBase: trusted.URL + "/v2", ZoomOAuthBase: trusted.URL, DownloadOrigins: []string{trusted.URL}, ContractCallMaxBytes: func(context.Context) (int64, error) { return 1024, nil }})
	// Generated fake OAuth state; no external credential and no settings bypass.
	srv.token = uuid.NewString()
	srv.expiry = srv.now().Add(hour)
	_, _, err := srv.downloadURL(context.Background(), trusted.URL+"/audio")
	if err == nil || escaped {
		t.Fatal("cross-host redirect was followed")
	}
}

func TestArtifactLimitIsRequiredAndOverflowDetected(t *testing.T) {
	srv := New(Config{HTTP: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.Method != http.MethodGet || r.URL.Path != "/api/v1/settings/modules.contract_call_max_bytes" {
			t.Error("unexpected request for the core contract limit")
		}
		return nil, errors.New("core unavailable")
	})}})
	if _, err := srv.artifactByteLimit(context.Background(), "audio/wav"); err == nil {
		t.Fatal("unavailable core limit did not fail closed")
	}
	if body, err := readBounded(strings.NewReader("abcdef"), 5); err == nil || body != nil {
		t.Fatal("truncated body returned as success")
	}
	for _, size := range []int64{0, 1, 100, 1024} {
		srv.c.ContractCallMaxBytes = func(context.Context) (int64, error) { return size, nil }
		limit, err := srv.artifactByteLimit(context.Background(), "audio/wav")
		if err != nil {
			continue
		}
		body, err := readBounded(io.LimitReader(zeroReader{}, limit), limit)
		if err != nil {
			t.Fatal(err)
		}
		raw, err := json.Marshal(contractOK(map[string]string{"content_type": "audio/wav", "bytes_base64": strings.Repeat("A", ((len(body)+2)/3)*4)}))
		if err != nil {
			t.Fatal(err)
		}
		if int64(len(raw)+1) > size {
			t.Fatal("base64 envelope exceeds core setting")
		}
	}
}

type zeroReader struct{}

func (zeroReader) Read(p []byte) (int, error) { clear(p); return len(p), nil }

func TestVoicemailFileURLFallbackAndExpired(t *testing.T) {
	var fileURL atomic.Value
	trusted := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/v2/phone/voice_mails/") {
			writeJSON(w, httpOK, map[string]any{"id": "vm-sample", "file_url": fileURL.Load().(string)})
			return
		}
		if r.URL.Path == "/audio" {
			w.Header().Set("Content-Type", "audio/wav")
			io.WriteString(w, "synthetic voicemail")
			return
		}
		w.WriteHeader(http.StatusGone)
	}))
	defer trusted.Close()
	fileURL.Store(trusted.URL + "/audio")
	srv := New(Config{ZoomAPIBase: trusted.URL + "/v2", ZoomOAuthBase: trusted.URL, DownloadOrigins: []string{trusted.URL}, ContractCallMaxBytes: func(context.Context) (int64, error) { return 1024, nil }})
	srv.token = uuid.NewString()
	srv.expiry = srv.now().Add(hour)
	_, body, err := srv.Download(context.Background(), "voicemail:vm-sample")
	if err != nil || string(body) != "synthetic voicemail" {
		t.Fatalf("file_url fallback failed: %v", err)
	}
	fileURL.Store(trusted.URL + "/gone")
	_, _, err = srv.Download(context.Background(), "voicemail:vm-sample")
	var op *operationError
	if !errors.As(err, &op) || op.Code != "expired" {
		t.Fatalf("gone artifact: %v", err)
	}
}

func TestZoomDownloadHostAllowlist(t *testing.T) {
	srv := New(Config{})
	for _, tc := range []struct {
		location string
		allowed  bool
	}{
		{"https://zoom.us/audio", true}, {"https://api.zoom.us/audio", true},
		{"https://us02web.zoom.us/rec/download/sample", true}, {"https://US06WEB.ZOOM.US/audio", true},
		{"http://us02web.zoom.us/audio", false}, {"https://zoom.us.evil.example/audio", false},
		{"https://evilzoom.us/audio", false}, {"https://zoom.us:8443/audio", false},
		{"https://user:pass@us02web.zoom.us/audio", false}, {"file:///audio", false},
	} {
		if got := srv.downloadHostAllowed(tc.location); got != tc.allowed {
			t.Errorf("%s allowed=%t", tc.location, got)
		}
	}
	fake := New(Config{DownloadOrigins: []string{"http://127.0.0.1:12345"}})
	if !fake.downloadHostAllowed("http://127.0.0.1:12345/audio") || fake.downloadHostAllowed("https://us02web.zoom.us/audio") || fake.downloadHostAllowed("http://127.0.0.1:12346/audio") {
		t.Fatal("fake origins did not replace the production allowlist")
	}
}

func TestCloudRecordingSubdomainDownload(t *testing.T) {
	fakeToken := uuid.NewString()
	local := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/rec/download/sample" || r.Header.Get("Authorization") != "Bearer "+fakeToken {
			t.Error("wrong download request")
		}
		w.Header().Set("Content-Type", "audio/wav")
		io.WriteString(w, "Sample v. Placeholder recording")
	}))
	defer local.Close()
	localURL, _ := url.Parse(local.URL)
	// Only this fixture URL can be rewritten to loopback; no external connection.
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.String() != "https://us02web.zoom.us/rec/download/sample" {
			return nil, errors.New("unexpected fixture URL")
		}
		copy := r.Clone(r.Context())
		copy.URL.Scheme, copy.URL.Host = localURL.Scheme, localURL.Host
		return http.DefaultTransport.RoundTrip(copy)
	})}
	srv := New(Config{HTTP: client, ContractCallMaxBytes: func(context.Context) (int64, error) { return 1024, nil }})
	srv.token, srv.expiry = fakeToken, srv.now().Add(hour)
	ct, body, err := srv.downloadURL(context.Background(), "https://us02web.zoom.us/rec/download/sample")
	if err != nil || ct != "audio/wav" || string(body) != "Sample v. Placeholder recording" {
		t.Fatalf("subdomain download failed: %v", err)
	}
}
