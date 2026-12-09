package phonezoom

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// PRD 9.2 and CORE-44: a share link is read once, its bytes go to Zoom as an
// attachment of the right type, and no error or log line repeats the link.
func TestFetchShareLink(t *testing.T) {
	png := []byte("\x89PNG\r\n\x1a\nsynthetic")
	big := bytes.Repeat([]byte("a"), zoomSMSAttachmentMaxBytes+1)
	hits := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		if r.Header.Get("Authorization") != "" {
			t.Error("a share link read carried an Authorization header")
		}
		switch r.URL.Path {
		case "/png":
			w.Header().Set("Content-Type", "application/octet-stream")
			_, _ = w.Write(png)
		case "/gif":
			w.Header().Set("Content-Type", "image/gif; charset=binary")
			_, _ = w.Write([]byte("GIF89a"))
		case "/big":
			_, _ = w.Write(big)
		case "/gone":
			http.Error(w, "gone", http.StatusGone)
		default:
			http.Error(w, "boom", http.StatusInternalServerError)
		}
	}))
	defer srv.Close()
	var logs bytes.Buffer
	s := New(Config{HTTP: srv.Client(), Log: log.New(&logs, "", 0)})
	ctx := context.Background()

	a, err := s.fetchShareLink(ctx, srv.URL+"/png?sig=synthetic-signature")
	if err != nil || a.Type != "PNG" || a.Base64 != base64.StdEncoding.EncodeToString(png) || hits != 1 {
		t.Fatalf("png: %+v %v hits=%d", a, err, hits)
	}
	if a, err := s.fetchShareLink(ctx, srv.URL+"/gif?sig=x"); err != nil || a.Type != "GIF" {
		t.Fatalf("gif: %+v %v", a, err)
	}
	for _, tc := range []struct{ link, code string }{
		{srv.URL + "/gone?sig=synthetic-signature", "not_found"},
		{srv.URL + "/broken?sig=synthetic-signature", "unavailable"},
		{srv.URL + "/big?sig=synthetic-signature", "too_large"},
		{"ftp://files.example.test/x?sig=synthetic-signature", "invalid_input"},
		{"https://user:pw@files.example.test/x?sig=synthetic-signature", "invalid_input"},
		{"http://127.0.0.1:1/closed?sig=synthetic-signature", "unavailable"},
	} {
		_, err := s.fetchShareLink(ctx, tc.link)
		var oe *operationError
		var ie *inputErr
		switch {
		case tc.code == "invalid_input" && errors.As(err, &ie):
		case tc.code != "invalid_input" && errors.As(err, &oe) && oe.Code == tc.code:
		default:
			t.Fatalf("%s: %v, want %s", tc.link, err, tc.code)
		}
		if strings.Contains(err.Error(), "synthetic-signature") || strings.Contains(err.Error(), srv.URL) {
			t.Fatalf("error repeats the link: %v", err)
		}
	}
	if strings.Contains(logs.String(), "synthetic-signature") || strings.Contains(logs.String(), srv.URL) {
		t.Fatalf("log repeats the link: %s", logs.String())
	}
}

func TestZoomSMSType(t *testing.T) {
	for ct, want := range map[string]string{
		"image/png": "PNG", "image/gif": "GIF", "image/jpeg": "JPG", "audio/mpeg": "AUDIO",
		"video/mp4": "VIDEO", "application/pdf": "OTHER", "": "OTHER",
	} {
		if got := zoomSMSType(ct); got != want {
			t.Errorf("%q = %q, want %q", ct, got, want)
		}
	}
}

// MOD-ZSM-04: only Zoom refusing the send itself is final. A sign-in failure, a
// rate limit or an outage can be retried.
func TestSMSRefusal(t *testing.T) {
	for status, want := range map[int]bool{400: true, 403: true, 404: true, 422: true, 401: false, 429: false, 500: false, 503: false} {
		if _, got := smsRefusal(&zoomAPIError{Status: status}); got != want {
			t.Errorf("HTTP %d refused=%v, want %v", status, got, want)
		}
	}
	if _, got := smsRefusal(errors.New("dial failed")); got {
		t.Error("a transport error read as a refusal")
	}
}
