package zoom

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"strconv"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestCRCResponse(t *testing.T) {
	secret := uuid.NewString()
	plain := "plain-token-avery"
	gotPlain, enc, err := CRCResponse(secret, plain)
	if err != nil {
		t.Fatal(err)
	}
	if gotPlain != plain {
		t.Fatalf("plainToken = %q, want %q", gotPlain, plain)
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(plain))
	want := hex.EncodeToString(mac.Sum(nil))
	if enc != want {
		t.Fatalf("encryptedToken = %q, want %q", enc, want)
	}
}

func signBody(secret string, timestamp string, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte("v0:" + timestamp + ":" + string(body)))
	return "v0=" + hex.EncodeToString(mac.Sum(nil))
}

func TestVerifySignatureOK(t *testing.T) {
	secret := uuid.NewString()
	body := []byte(`{"event":"phone.callee_call_log_completed","payload":{}}`)
	now := time.Date(2026, 9, 1, 14, 0, 0, 0, time.UTC)
	ts := "1788271200" // seconds for now
	sig := signBody(secret, ts, body)
	ok, reason := VerifySignature(secret, body, sig, ts, now)
	if !ok {
		t.Fatalf("expected ok, got reason=%q", reason)
	}
}

func TestVerifySignatureOKMilliseconds(t *testing.T) {
	secret := uuid.NewString()
	body := []byte(`{"event":"meeting.started"}`)
	now := time.Date(2026, 9, 1, 14, 0, 0, 0, time.UTC)
	ts := "1788271200000" // ms
	sig := signBody(secret, ts, body)
	ok, reason := VerifySignature(secret, body, sig, ts, now)
	if !ok {
		t.Fatalf("expected ok with ms timestamp, got reason=%q", reason)
	}
}

func TestVerifySignatureMismatch(t *testing.T) {
	secret := uuid.NewString()
	body := []byte(`{"event":"x"}`)
	now := time.Unix(1788271200, 0).UTC()
	ts := "1788271200"
	ok, reason := VerifySignature(secret, body, "v0=deadbeef", ts, now)
	if ok {
		t.Fatal("expected mismatch failure")
	}
	if reason != "signature mismatch" {
		t.Fatalf("reason = %q, want signature mismatch", reason)
	}
}

func TestVerifySignatureMissingHeaders(t *testing.T) {
	now := time.Now().UTC()
	if ok, reason := VerifySignature(uuid.NewString(), []byte("{}"), "", "1", now); ok || reason != "missing x-zm-signature" {
		t.Fatalf("missing sig: ok=%v reason=%q", ok, reason)
	}
	if ok, reason := VerifySignature(uuid.NewString(), []byte("{}"), "v0=x", "", now); ok || reason != "missing x-zm-request-timestamp" {
		t.Fatalf("missing ts: ok=%v reason=%q", ok, reason)
	}
}

func TestVerifySignatureStale(t *testing.T) {
	secret := uuid.NewString()
	body := []byte(`{"event":"x"}`)
	now := time.Unix(1788271200, 0).UTC()
	ts := "1788267600" // 3600s earlier
	sig := signBody(secret, ts, body)
	ok, reason := VerifySignature(secret, body, sig, ts, now)
	if ok {
		t.Fatal("expected stale rejection")
	}
	if reason != "stale timestamp (replay window exceeded)" {
		t.Fatalf("reason = %q", reason)
	}
}

func TestVerifySignatureUnparseable(t *testing.T) {
	ok, reason := VerifySignature(uuid.NewString(), []byte("{}"), "v0=x", "not-a-number", time.Now().UTC())
	if ok || reason != "unparseable timestamp" {
		t.Fatalf("ok=%v reason=%q", ok, reason)
	}
}

func TestCRCResponseRefusesEmptySecret(t *testing.T) {
	_, encrypted, err := CRCResponse("", "sample-challenge")
	if err == nil || encrypted != "" {
		t.Fatal("empty CRC secret accepted")
	}
}

func TestCRCResponseRejectsUnsafeTokens(t *testing.T) {
	secret := uuid.NewString()
	for _, plain := range []string{"", "v0:1788271200:{}", "sample token", "sample\n", "sample\r", "sample/token", "sample+token", "sample=token", "sample.token", "é", "Ａ", "sample\x00token"} {
		t.Run(plain, func(t *testing.T) {
			out, encrypted, err := CRCResponse(secret, plain)
			if err == nil || out != "" || encrypted != "" {
				t.Fatal("unsafe CRC token was signed")
			}
		})
	}
}

func TestCRCResponseCannotSignEvent(t *testing.T) {
	secret := uuid.NewString()
	now := time.Now().UTC()
	ts := strconv.FormatInt(now.Unix(), 10)
	body := []byte(`{"event":"meeting.started","payload":{}}`)
	// The old helper signed the event signature's complete HMAC input as a CRC.
	_, encrypted, err := CRCResponse(secret, "v0:"+ts+":"+string(body))
	if err == nil || encrypted != "" {
		t.Fatal("CRC signed the event signature input")
	}
	// An allowed CRC reply must also fail as an event signature.
	_, encrypted, err = CRCResponse(secret, "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_")
	if err != nil {
		t.Fatal(err)
	}
	if ok, reason := VerifySignature(secret, body, "v0="+encrypted, ts, now); ok || reason != "signature mismatch" {
		t.Fatalf("CRC reply used as event signature: ok=%v reason=%q", ok, reason)
	}
}

func TestSignatureReplayWindowBoundaries(t *testing.T) {
	secret := uuid.NewString()
	now := time.Date(2026, 11, 19, 12, 0, 0, 0, time.UTC)
	body := []byte(`{"event":"meeting.started"}`)
	for _, offset := range []time.Duration{-301 * time.Second, -300 * time.Second, 300 * time.Second, 301 * time.Second} {
		at := now.Add(offset)
		for _, ts := range []string{strconv.FormatInt(at.Unix(), 10), strconv.FormatInt(at.UnixMilli(), 10)} {
			ok, reason := VerifySignature(secret, body, signBody(secret, ts, body), ts, now)
			want := offset >= -5*time.Minute && offset <= 5*time.Minute
			if ok != want {
				t.Fatalf("offset %s, timestamp %s: ok=%v reason=%q", offset, ts, ok, reason)
			}
		}
	}
	for _, ts := range []string{"9223372036854775807", "-9223372036854775808"} {
		if ok, _ := VerifySignature(secret, body, signBody(secret, ts, body), ts, now); ok {
			t.Fatal("out-of-range timestamp accepted")
		}
	}
}
