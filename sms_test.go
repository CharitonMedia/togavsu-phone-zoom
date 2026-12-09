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
// The link's host is the firm's public domain; only its /share/f/ path is read,
// from the core's own origin.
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
		case "/share/f/png-synthetic-signature":
			w.Header().Set("Content-Type", "application/octet-stream")
			_, _ = w.Write(png)
		case "/share/f/gif-synthetic-signature":
			w.Header().Set("Content-Type", "image/gif; charset=binary")
			_, _ = w.Write([]byte("GIF89a"))
		case "/share/f/big-synthetic-signature":
			_, _ = w.Write(big)
		case "/share/f/gone-synthetic-signature":
			http.Error(w, "gone", http.StatusGone)
		default:
			http.Error(w, "boom", http.StatusInternalServerError)
		}
	}))
	defer srv.Close()
	var logs bytes.Buffer
	s := New(Config{Core: srv.URL, HTTP: srv.Client(), Log: log.New(&logs, "", 0)})
	ctx := context.Background()

	a, err := s.fetchShareLink(ctx, "https://firm.example.test/share/f/png-synthetic-signature")
	if err != nil || a.Type != "PNG" || a.Base64 != base64.StdEncoding.EncodeToString(png) || hits != 1 {
		t.Fatalf("png: %+v %v hits=%d", a, err, hits)
	}
	if a, err := s.fetchShareLink(ctx, srv.URL+"/share/f/gif-synthetic-signature"); err != nil || a.Type != "GIF" {
		t.Fatalf("gif: %+v %v", a, err)
	}
	for _, tc := range []struct{ link, code string }{
		{"https://firm.example.test/share/f/gone-synthetic-signature", "not_found"},
		{"https://firm.example.test/share/f/broken-synthetic-signature", "unavailable"},
		{"https://firm.example.test/share/f/big-synthetic-signature", "too_large"},
		{"ftp://files.example.test/share/f/x-synthetic-signature", "invalid_input"},
		{"https://user:pw@files.example.test/share/f/x-synthetic-signature", "invalid_input"},
		{"https://firm.example.test/files/x-synthetic-signature", "invalid_input"},
		{"https://firm.example.test/share/f/x/../../admin-synthetic-signature", "invalid_input"},
		{"https://firm.example.test/share/f/x-synthetic-signature?next=elsewhere", "invalid_input"},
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
	// A core that can't be reached is unavailable.
	closed := New(Config{Core: "http://127.0.0.1:1", Log: log.New(&logs, "", 0)})
	if _, err := closed.fetchShareLink(ctx, "https://firm.example.test/share/f/x-synthetic-signature"); err == nil {
		t.Fatal("a closed core read as a file")
	} else if oe := (*operationError)(nil); !errors.As(err, &oe) || oe.Code != "unavailable" {
		t.Fatalf("closed core: %v", err)
	}
	if strings.Contains(logs.String(), "synthetic-signature") || strings.Contains(logs.String(), srv.URL) {
		t.Fatalf("log repeats the link: %s", logs.String())
	}
}

// Review P2, MOD-ZSM-03: a share link read goes only to the core's origin. A link
// naming another host is read from the core, never from that host; plain http is
// refused when the core is https; a redirect off the core's origin is refused and
// not followed, while one on it is followed.
func TestFetchShareLinkPinnedToCore(t *testing.T) {
	otherHits := 0
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		otherHits++
		_, _ = w.Write([]byte("not a firm file"))
	}))
	defer other.Close()
	coreHits := 0
	var core *httptest.Server
	core = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		coreHits++
		switch r.URL.Path {
		case "/share/f/away":
			http.Redirect(w, r, other.URL+"/share/f/away", http.StatusFound)
		case "/share/f/moved":
			http.Redirect(w, r, core.URL+"/share/f/here", http.StatusFound)
		case "/share/f/here":
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write([]byte("\x89PNG\r\n\x1a\nfrom-core"))
		default:
			http.Error(w, "gone", http.StatusGone)
		}
	}))
	defer core.Close()
	var logs bytes.Buffer
	s := New(Config{Core: core.URL, HTTP: http.DefaultClient, Log: log.New(&logs, "", 0)})
	ctx := context.Background()

	// The other server's own address is not read: its path goes to the core.
	if a, err := s.fetchShareLink(ctx, other.URL+"/share/f/here"); err != nil || a.Type != "PNG" {
		t.Fatalf("link naming another host: %+v %v", a, err)
	}
	if otherHits != 0 {
		t.Fatalf("the other host was contacted %d times", otherHits)
	}
	if _, err := s.fetchShareLink(ctx, "https://firm.example.test/share/f/away"); err == nil {
		t.Fatal("a redirect off the core was followed")
	} else if ie := (*inputErr)(nil); !errors.As(err, &ie) {
		t.Fatalf("redirect off the core: %v, want invalid_input", err)
	}
	if otherHits != 0 {
		t.Fatalf("a redirect reached the other host %d times", otherHits)
	}
	if a, err := s.fetchShareLink(ctx, "https://firm.example.test/share/f/moved"); err != nil || a.Type != "PNG" {
		t.Fatalf("redirect on the core: %+v %v", a, err)
	}

	// An https core takes only https links.
	tls := New(Config{Core: "https://core.example.test", Log: log.New(&logs, "", 0)})
	if _, err := tls.fetchShareLink(ctx, "http://firm.example.test/share/f/here"); err == nil {
		t.Fatal("plain http accepted with an https core")
	} else if ie := (*inputErr)(nil); !errors.As(err, &ie) {
		t.Fatalf("plain http: %v, want invalid_input", err)
	}
	if coreHits != 4 {
		t.Fatalf("core read %d times, want 4", coreHits)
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
