package zoom

import (
	"encoding/hex"
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/CharitonMedia/togavsu/pkg/modulekit"
)

// CRCResponse builds Zoom's endpoint.url_validation challenge reply.
// encryptedToken = hex(HMAC-SHA256(plainToken, secret)).
// Restrict challenges to ASCII token characters so a CRC cannot sign the
// colon-delimited input used by Zoom's event signatures with the same secret.
func CRCResponse(secret, plainToken string) (plainTokenOut, encryptedToken string, err error) {
	if plainToken == "" || strings.Trim(plainToken, "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_") != "" {
		return "", "", errors.New("invalid CRC plainToken")
	}
	encryptedToken, err = modulekit.ProviderCRC(secret, plainToken)
	return plainToken, encryptedToken, err
}

// VerifySignature checks x-zm-signature over the raw body with a five-minute
// replay window. Timestamps greater than 1e12 are treated as milliseconds for
// the window only; the HMAC always uses the raw header string.
func VerifySignature(secret string, rawBody []byte, signature, timestamp string, now time.Time) (ok bool, reason string) {
	if secret == "" {
		return false, "webhook secret not set"
	}
	if signature == "" {
		return false, "missing x-zm-signature"
	}
	if timestamp == "" {
		return false, "missing x-zm-request-timestamp"
	}
	at, err := timestampTime(timestamp)
	if err != nil {
		return false, "unparseable timestamp"
	}
	delta := now.Sub(at)
	window := webhookReplayWindow
	if delta < -window || delta > window {
		return false, "stale timestamp (replay window exceeded)"
	}
	decoded, err := hex.DecodeString(strings.TrimPrefix(signature, "v0="))
	if !strings.HasPrefix(signature, "v0=") || err != nil || modulekit.VerifyProviderHMAC(secret, []byte("v0:"+timestamp+":"+string(rawBody)), decoded) != nil {
		return false, "signature mismatch"
	}
	return true, ""
}

func timestampTime(raw string) (time.Time, error) {
	n, err := strconv.ParseInt(raw, ten, sixty+four)
	if err != nil {
		return time.Time{}, err
	}
	if n > oneE12 {
		return time.UnixMilli(n), nil
	}
	return time.Unix(n, 0), nil
}
