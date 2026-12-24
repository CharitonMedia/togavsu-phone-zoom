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
					if strings.HasPrefix(path, "/contracts/") {
						// Brokered calls carry the v2 sender binding and the contract
						// headers (contract rules, "What a provider checks").
						h = signedContractHeaders(secret, tc.at, "phone", "phone.provider.v1", "softphone", []byte(raw))
					}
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

// signedContractHeaders builds the headers the core's broker sends on a forwarded
// contract call: v1 and v2 signatures for sender, and the contract headers.
func signedContractHeaders(secret string, at time.Time, sender, contract, op string, body []byte) http.Header {
	h := modulekit.SignWebhookSenderHeaders(secret, at, sender, body)
	h.Set("X-Togavsu-Contract", contract)
	h.Set("X-Togavsu-Contract-Operation", op)
	h.Set("X-Togavsu-Contract-Consumer", sender)
	return h
}

// Contract rules, "What a provider checks": every contract path, the pre-batch-3
// phone and meetings ones included, refuses a call with 401 unless both
// signatures verify, the sender is the consumer header and not the core, and the
// contract and operation headers name the path. MOD-ZSM-05 for the existing paths.
func TestContractCallsCheckSenderAndHeaders(t *testing.T) {
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	secret := uuid.NewString()
	srv := New(Config{WebhookSecret: secret, Now: func() time.Time { return now }})
	for _, tc := range []struct{ path, contract, op, sender string }{
		{"/contracts/phone/softphone", "phone.provider.v1", "softphone", "phone"},
		{"/contracts/phone/place_call", "phone.provider.v1", "place_call", "phone"},
		{"/contracts/meetings/summary", "meetings.provider.v1", "summary", "phone"},
		{"/contracts/sms/numbers", "sms.provider.v1", "numbers", "texting"},
		{"/contracts/sms/send", "sms.provider.v1", "send", "texting"},
		{"/contracts/sms/media", "sms.provider.v1", "media", "texting"},
		{"/contracts/sms/media_filed", "sms.provider.v1", "media_filed", "texting"},
	} {
		body := []byte(`{"request_id":"` + uuid.NewString() + `","input":{}}`)
		for _, bad := range []struct {
			name   string
			mutate func(http.Header)
		}{
			{"missing_v2", func(h http.Header) { h.Del(modulekit.SenderSignatureHeader) }},
			{"forged_v2", func(h http.Header) {
				h.Set(modulekit.SenderSignatureHeader, modulekit.SignWebhookSenderHeaders(uuid.NewString(), now, tc.sender, body).Get(modulekit.SenderSignatureHeader))
			}},
			{"v2_for_another_sender", func(h http.Header) {
				h.Set(modulekit.SenderHeader, "documents")
			}},
			{"missing_sender", func(h http.Header) { h.Del(modulekit.SenderHeader) }},
			{"consumer_mismatch", func(h http.Header) { h.Set("X-Togavsu-Contract-Consumer", "documents") }},
			{"consumer_missing", func(h http.Header) { h.Del("X-Togavsu-Contract-Consumer") }},
			{"consumer_repeated", func(h http.Header) { h.Add("X-Togavsu-Contract-Consumer", tc.sender) }},
			{"wrong_contract", func(h http.Header) { h.Set("X-Togavsu-Contract", "signature.request.v1") }},
			{"missing_contract", func(h http.Header) { h.Del("X-Togavsu-Contract") }},
			{"wrong_operation", func(h http.Header) { h.Set("X-Togavsu-Contract-Operation", "backfill") }},
			{"missing_operation", func(h http.Header) { h.Del("X-Togavsu-Contract-Operation") }},
		} {
			t.Run(tc.path+"/"+bad.name, func(t *testing.T) {
				h := signedContractHeaders(secret, now, tc.sender, tc.contract, tc.op, body)
				bad.mutate(h)
				r := httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(string(body)))
				r.Header = h
				w := httptest.NewRecorder()
				srv.Handler().ServeHTTP(w, r)
				if w.Code != http.StatusUnauthorized {
					t.Fatalf("status %d, want 401: %s", w.Code, w.Body.String())
				}
			})
		}
		t.Run(tc.path+"/sender_core", func(t *testing.T) {
			h := modulekit.SignCoreWebhookHeaders(secret, now, body)
			h.Set("X-Togavsu-Contract", tc.contract)
			h.Set("X-Togavsu-Contract-Operation", tc.op)
			h.Set("X-Togavsu-Contract-Consumer", "core")
			if _, err := modulekit.VerifyWebhookSender(secret, h, body, now, time.Minute); err != nil {
				t.Fatalf("core headers don't verify, so the test proves nothing: %v", err)
			}
			r := httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(string(body)))
			r.Header = h
			w := httptest.NewRecorder()
			srv.Handler().ServeHTTP(w, r)
			if w.Code != http.StatusUnauthorized {
				t.Fatalf("status %d, want 401: %s", w.Code, w.Body.String())
			}
		})
	}
	// place_call needs no Zoom request or database, so a correct call proves the
	// checks pass a real broker call through.
	body := []byte(`{"request_id":"` + uuid.NewString() + `","input":{"provider_user_id":"zu_jordan_testwell","to_e164":"+15555550100"}}`)
	r := httptest.NewRequest(http.MethodPost, "/contracts/phone/place_call", strings.NewReader(string(body)))
	r.Header = signedContractHeaders(secret, now, "phone", "phone.provider.v1", "place_call", body)
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, r)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"ok":true`) || !strings.Contains(w.Body.String(), `"open_url":"zoomphonecall://+15555550100"`) {
		t.Fatalf("a correct call answered %d: %s", w.Code, w.Body.String())
	}
}
