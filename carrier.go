package phonezoom

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/CharitonMedia/togavsu-phone-zoom/internal/zoom"
)

// carrierRecord is sms.provider.v1's carrier record: what Zoom sent, kept as
// evidence of where a text came from and when. PayloadBase64 is the body with every
// media address, share link and signed URL replaced by [removed] and every other
// byte as received; PayloadSHA256 is the hash of the original bytes and Redacted
// lists the paths of the values replaced.
type carrierRecord struct {
	Source            string            `json:"source"`
	ReceivedAt        string            `json:"received_at"`
	Headers           map[string]string `json:"headers"`
	PayloadBase64     string            `json:"payload_base64"`
	PayloadSHA256     string            `json:"payload_sha256"`
	Redacted          []string          `json:"redacted"`
	SignatureVerified bool              `json:"signature_verified"`
}

// Carrier record sources.
const (
	sourceWebhook     = "webhook"
	sourceAPIResponse = "api_response"
)

// carrierRecordMaxBytes is the contract's limit on a carrier record's body, 256 KiB.
var carrierRecordMaxBytes = one << (sixteen + two)

// Zoom's webhook signing and timing headers, and the tracking id Zoom puts on its
// webhooks and API answers.
const (
	zoomSignatureHeader  = "x-zm-signature"
	zoomTimestampHeader  = "x-zm-request-timestamp"
	zoomTrackingIDHeader = "x-zm-trackingid"
)

// The only headers a carrier record keeps, by source: the ones Zoom signs and
// times a webhook with, plus content-type, date and Zoom's tracking id. Every
// other header is left out, Zoom's verification token in authorization and any
// cookie above all.
var (
	webhookRecordHeaders     = []string{zoomSignatureHeader, zoomTimestampHeader, "content-type", "date", zoomTrackingIDHeader}
	apiResponseRecordHeaders = []string{"content-type", "date", zoomTrackingIDHeader}
)

// newCarrierRecord builds a record from the exact bytes received at at, keeping
// only the named headers. verified is the signature check already made on raw, the
// original bytes. shareLinks are the CORE-44 links the module was given for a send,
// if any. Before the record is made, zoom.RedactMedia replaces every attachment
// address, share link and signed URL in the bytes with [removed]. It returns nil,
// and logs why without the body, when the body is over carrierRecordMaxBytes or
// can't be read as JSON, since then its media addresses can't be found.
func (s *Server) newCarrierRecord(source, what string, at time.Time, h http.Header, keep []string, raw []byte, verified bool, shareLinks []string) *carrierRecord {
	if len(raw) > carrierRecordMaxBytes {
		s.c.Log.Printf("phone-zoom: carrier record left out: the %s body is %d bytes, over the 256 KiB limit", what, len(raw))
		return nil
	}
	sum := sha256.Sum256(raw)
	redactedBody, paths, err := zoom.RedactMedia(raw, shareLinks)
	if err != nil {
		s.c.Log.Printf("phone-zoom: carrier record left out: the %s body can't be read for its media addresses: %v", what, err)
		return nil
	}
	headers := map[string]string{}
	for _, name := range keep {
		if values := h.Values(name); len(values) > zero {
			headers[strings.ToLower(name)] = strings.Join(values, ", ")
		}
	}
	return &carrierRecord{
		Source:            source,
		ReceivedAt:        at.UTC().Format(time.RFC3339Nano),
		Headers:           headers,
		PayloadBase64:     base64.StdEncoding.EncodeToString(redactedBody),
		PayloadSHA256:     hex.EncodeToString(sum[:]),
		Redacted:          paths,
		SignatureVerified: verified,
	}
}

// smsWebhookEvents are the Zoom webhooks that become sms.provider.v1 events, and so
// get a carrier record.
var smsWebhookEvents = map[string]bool{
	"phone.sms_received":    true,
	"phone.sms_sent":        true,
	"phone.sms_sent_failed": true,
}

// webhookRecord is the carrier record of a Zoom texting webhook, or nil for any
// other webhook. verified is the result of the module's own signature check on
// these bytes, made before anything is removed. An inbound text's attachment
// download_url and file_url are removed from the record.
func (s *Server) webhookRecord(event string, at time.Time, h http.Header, raw []byte, verified bool) *carrierRecord {
	if !smsWebhookEvents[event] {
		return nil
	}
	return s.newCarrierRecord(sourceWebhook, event+" webhook", at, h, webhookRecordHeaders, raw, verified, nil)
}

// carrierRecordOf is an inbox row's carrier record as stored, or nil (JSON null).
func carrierRecordOf(ctx context.Context, tx *sql.Tx, inboxID string) (json.RawMessage, error) {
	var record []byte
	err := tx.QueryRowContext(ctx, `SELECT record FROM carrier_records WHERE inbox_id=$1`, inboxID).Scan(&record)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return json.RawMessage(record), nil
}
