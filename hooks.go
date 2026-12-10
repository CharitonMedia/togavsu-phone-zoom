package phonezoom

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/CharitonMedia/togavsu-phone-zoom/internal/zoom"
	"github.com/google/uuid"
)

// zoomHook is POST /hooks/zoom: verify before CRC or store, ACK, then process events.
func (s *Server) zoomHook(w http.ResponseWriter, r *http.Request) {
	// The receive time and the exact bytes are taken before anything is parsed, for
	// a texting event's carrier record.
	at := s.now()
	raw, err := readBounded(r.Body, int64(maxBodyBytes))
	if err != nil {
		http.Error(w, "unreadable", http.StatusBadRequest)
		return
	}

	var envelope map[string]any
	_ = json.Unmarshal(raw, &envelope)
	event, _ := envelope["event"].(string)

	secret, err := s.webhookSecret(r.Context())
	if err != nil {
		http.Error(w, "Zoom settings are unavailable", http.StatusServiceUnavailable)
		return
	}
	sig := r.Header.Get("x-zm-signature")
	ts := r.Header.Get("x-zm-request-timestamp")
	ok, reason := zoom.VerifySignature(secret, raw, sig, ts, s.now())

	if event == "endpoint.url_validation" {
		if secret == "" {
			http.Error(w, "webhook secret not set", http.StatusServiceUnavailable)
			return
		}
		if !ok {
			if _, err := s.insertInbox(r.Context(), event, raw, false, reason, false); err != nil {
				s.c.Log.Printf("phone-zoom: inbox insert failed: %v", err)
				http.Error(w, "Unable to store the webhook", http.StatusInternalServerError)
				return
			}
			http.Error(w, "Invalid Zoom validation signature or timestamp", http.StatusUnauthorized)
			return
		}
		payload, _ := envelope["payload"].(map[string]any)
		plain, _ := payload["plainToken"].(string)
		outPlain, enc, err := zoom.CRCResponse(secret, plain)
		if err != nil {
			writeJSON(w, httpBadRequest, map[string]string{"message": "invalid plainToken; use only letters, digits, '-' and '_'"})
			return
		}
		writeJSON(w, httpOK, map[string]string{
			"plainToken":     outPlain,
			"encryptedToken": enc,
		})
		return
	}

	// MOD-ZSM-02: a text event that fails the check is refused and stored nowhere.
	if !ok && zoom.IsSMSEvent(event) {
		http.Error(w, "Invalid Zoom signature or timestamp", http.StatusUnauthorized)
		return
	}
	record := s.webhookRecord(event, at, r.Header, raw, ok)
	if _, err := s.insertInboxAt(r.Context(), event, raw, ok, reason, false, at, record); err != nil {
		s.c.Log.Printf("phone-zoom: inbox insert failed: %v", err)
		http.Error(w, "Unable to store the webhook", http.StatusInternalServerError)
		return
	}
	writeJSON(w, httpOK, map[string]string{"status": "ok"})
}

// insertInbox commits before acknowledgement. The raw-body digest dedupes verified retries; dismissed rows cannot block them.
func (s *Server) insertInbox(ctx context.Context, event string, raw []byte, verified bool, reason string, backfilled bool) (bool, error) {
	return s.insertInboxAt(ctx, event, raw, verified, reason, backfilled, s.now(), nil)
}

// insertInboxAt is insertInbox with the time the webhook was received and its
// carrier record, committed together. A retry that dedupes keeps the first
// delivery's record. The record waits in carrier_records only until the row's
// contract event goes out.
func (s *Server) insertInboxAt(ctx context.Context, event string, raw []byte, verified bool, reason string, backfilled bool, at time.Time, record *carrierRecord) (bool, error) {
	if s.c.DB == nil {
		return false, fmt.Errorf("module database is unavailable")
	}
	digest := sha256.Sum256(raw)
	key := hex.EncodeToString(digest[:])
	if backfilled {
		key = "backfill:" + key
	}
	status := "received"
	if !verified {
		status = "dismissed"
	}
	var full map[string]any
	if err := json.Unmarshal(raw, &full); err != nil {
		return false, err
	}
	// A text's attachment addresses don't stay in the inbox: they go to
	// artifact_locations, the one copy the media operation reads, and the stored
	// payload keeps the attachment without them. The digest above is of the bytes
	// as received, so a retry still dedupes.
	stored := raw
	var locations map[string]string
	if zoom.IsSMSEvent(event) {
		var err error
		if stored, locations, err = zoom.StripSMSAttachmentURLs(event, raw); err != nil {
			return false, err
		}
	}
	tx, err := s.c.DB.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	id := uuid.NewString()
	res, err := tx.ExecContext(ctx, `INSERT INTO webhook_inbox(id,delivery_key,received_at,event_name,zoom_object_id,signature_ok,status,status_detail,payload,backfilled,next_attempt_at)
 VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9::jsonb,$10,$3) ON CONFLICT(delivery_key) WHERE signature_ok DO NOTHING`,
		id, key, at, event, zoomObjectID(full), verified, status, reason, string(stored), backfilled)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	if n > int64(zero) {
		for ref, location := range locations {
			if _, err := tx.ExecContext(ctx, `INSERT INTO artifact_locations(ref,download_url)VALUES($1,$2) ON CONFLICT(ref) DO UPDATE SET download_url=EXCLUDED.download_url`, ref, location); err != nil {
				return false, err
			}
		}
	}
	if n > int64(zero) && record != nil {
		b, err := json.Marshal(record)
		if err != nil {
			return false, err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO carrier_records(inbox_id,record) VALUES($1,$2::jsonb)`, id, string(b)); err != nil {
			return false, err
		}
	}
	return n > int64(zero), tx.Commit()
}

func zoomObjectID(full map[string]any) string {
	payload, _ := full["payload"].(map[string]any)
	if payload == nil {
		return ""
	}
	obj, _ := payload["object"].(map[string]any)
	if obj == nil {
		return ""
	}
	for _, k := range []string{"id", "uuid", "call_id", "recording_id", "message_id"} {
		if v := obj[k]; v != nil {
			return strings.TrimSpace(stringify(v))
		}
	}
	return ""
}

func stringify(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case float64:
		return strings.TrimSuffix(strings.TrimSuffix(jsonNumber(x), ".0"), ".")
	default:
		b, _ := json.Marshal(v)
		return string(b)
	}
}

func jsonNumber(f float64) string {
	b, _ := json.Marshal(f)
	return string(b)
}

func (s *Server) pushContractEvent(ctx context.Context, contract, action string, data map[string]any, eventID string) error {
	// CORE-31 scopes every contract event under the contract name. Dotted types
	// such as call.completed must be sent as phone.provider.v1.call.completed;
	// a bare dotted name is refused as a forged core event.
	if action != contract && !strings.HasPrefix(action, contract+".") {
		action = contract + "." + action
	}
	occurredAt := s.now().UTC().Format(time.RFC3339Nano)
	payload, err := json.Marshal(map[string]any{
		"contract":    contract,
		"event":       strings.TrimPrefix(action, contract+"."),
		"event_id":    eventID,
		"occurred_at": occurredAt,
		"data":        data,
	})
	if err != nil {
		return err
	}
	body, err := json.Marshal(map[string]any{
		"id":          eventID,
		"contract":    contract,
		"consumer_id": phoneConsumerID,
		"occurred_at": occurredAt,
		"action":      action,
		"payload":     json.RawMessage(payload),
	})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		strings.TrimRight(s.c.Core, "/")+"/api/v1/modules/contracts/"+contract+"/events",
		bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Idempotency-Key", eventID)
	req.Header.Set("Authorization", "Bearer "+s.c.Token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := s.c.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	if resp.StatusCode != httpNoContent && resp.StatusCode != httpOK && resp.StatusCode != httpCreated {
		return &coreError{Status: resp.StatusCode, Code: "contract_event_failed", Detail: "push failed", Path: "/contracts/" + contract + "/events"}
	}
	return nil
}
