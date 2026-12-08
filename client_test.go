package phonezoom

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/CharitonMedia/togavsu-phone-zoom/internal/fakezoom"
	"github.com/google/uuid"
)

// fakeServer wires the module to the local fake Zoom with generated credentials
// held in a settings snapshot, so no core and no zoom.us host is involved.
func fakeServer(t *testing.T) (*Server, *fakezoom.Server, context.Context) {
	t.Helper()
	fake := fakezoom.Start(t, fakezoom.Config{TokenExpiresIn: 3600})
	fake.RecordRequests()
	srv := New(Config{HTTP: fake.Client(), ZoomAPIBase: fake.URL + "/v2", ZoomOAuthBase: fake.URL, DownloadOrigins: []string{fake.URL}})
	ctx := context.WithValue(context.Background(), settingsSnapshotKey{}, map[string]string{
		"zoom_account_id": uuid.NewString(), "zoom_client_id": uuid.NewString(), "zoom_client_secret": uuid.NewString(),
	})
	return srv, fake, ctx
}

func TestZoomRetryAfterIsHonored(t *testing.T) {
	srv, fake, ctx := fakeServer(t)
	fake.FailOnce("/users", 429)
	fake.RetryAfter("/users", "2")
	start := time.Now()
	users, err := srv.ListUsers(ctx)
	if err != nil || len(users) != 1 {
		t.Fatalf("users %v, %v", users, err)
	}
	if waited := time.Since(start); waited < 2*time.Second {
		t.Fatalf("retried after %v, want the 2 seconds Retry-After asked for", waited)
	}
}

func TestZoomRateLimitWaitStopsWithContext(t *testing.T) {
	srv, fake, ctx := fakeServer(t)
	fake.Fail("/users", 429)
	fake.RetryAfter("/users", "3600")
	ctx, cancel := context.WithCancel(ctx)
	time.AfterFunc(100*time.Millisecond, cancel)
	start := time.Now()
	if _, err := srv.ListUsers(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if time.Since(start) > 30*time.Second {
		t.Fatal("rate-limit wait ignored cancellation")
	}
}

func TestCreateMeetingSendsGMTStartTime(t *testing.T) {
	srv, fake, ctx := fakeServer(t)
	if _, _, err := srv.CreateMeeting(ctx, "zu_jordan_testwell", "Sample v. Placeholder consult", "2026-09-10T10:00:00-05:00", 30); err != nil {
		t.Fatal(err)
	}
	var body map[string]any
	for _, r := range fake.Requests() {
		if r.Path == "/v2/users/zu_jordan_testwell/meetings" {
			if err := json.Unmarshal(r.Body, &body); err != nil {
				t.Fatal(err)
			}
		}
	}
	if body["start_time"] != "2026-09-10T15:00:00Z" || body["duration"] != float64(30) || body["type"] != float64(2) {
		t.Fatalf("create meeting body %v", body)
	}
}

func TestMeetingPathUUIDMatchesEncodeURIComponentTwice(t *testing.T) {
	if got := meetingPathUUID("2OqAXA/LQU+XUmz7=="); got != "2OqAXA%252FLQU%252BXUmz7%253D%253D" {
		t.Fatalf("meetingPathUUID = %q", got)
	}
}
