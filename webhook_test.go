package phonezoom

import (
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/CharitonMedia/togavsu/pkg/modulekit"
	"github.com/google/uuid"
)

func TestTimestampedCoreRequests(t *testing.T) {
	now := time.Date(2026, 11, 19, 12, 0, 0, 0, time.UTC)
	secret := uuid.NewString()
	srv := New(Config{WebhookSecret: secret, Now: func() time.Time { return now }})
	for _, path := range []string{"/events", "/contracts/phone/softphone"} {
		t.Run(path, func(t *testing.T) {
			body := `{"request_id":"` + uuid.NewString() + `","input":{}}`
			for _, tc := range []struct {
				name   string
				at     time.Time
				mutate func(http.Header, *string)
				status int
			}{
				{name: "fresh", at: now, status: http.StatusOK},
				{name: "stale", at: now.Add(-6 * time.Minute), status: http.StatusUnauthorized},
				{name: "future", at: now.Add(6 * time.Minute), status: http.StatusUnauthorized},
				{name: "changed_body", at: now, status: http.StatusUnauthorized, mutate: func(_ http.Header, body *string) { *body += " " }},
				{name: "mismatched_header", at: now, status: http.StatusUnauthorized, mutate: func(h http.Header, _ *string) {
					h.Set(modulekit.TimestampHeader, strconv.FormatInt(now.Add(time.Second).Unix(), 10))
				}},
				{name: "refreshed_header_cannot_revive_stale_signature", at: now.Add(-6 * time.Minute), status: http.StatusUnauthorized, mutate: func(h http.Header, _ *string) {
					h.Set(modulekit.TimestampHeader, strconv.FormatInt(now.Unix(), 10))
				}},
				{name: "wrong_secret", at: now, status: http.StatusUnauthorized, mutate: func(h http.Header, _ *string) {
					h.Set(modulekit.SignatureHeader, modulekit.SignTimestampedWebhook(uuid.NewString(), now, []byte(body)))
				}},
				{name: "missing_signature", at: now, status: http.StatusUnauthorized, mutate: func(h http.Header, _ *string) { h.Del(modulekit.SignatureHeader) }},
			} {
				t.Run(tc.name, func(t *testing.T) {
					raw := body
					h := modulekit.SignWebhookHeaders(secret, tc.at, []byte(raw))
					if tc.mutate != nil {
						tc.mutate(h, &raw)
					}
					r := httptest.NewRequest(http.MethodPost, path, strings.NewReader(raw))
					r.Header = h
					w := httptest.NewRecorder()
					srv.Handler().ServeHTTP(w, r)
					if w.Code != tc.status {
						t.Fatalf("status %d, want %d: %s", w.Code, tc.status, w.Body.String())
					}
				})
			}
		})
	}
}
