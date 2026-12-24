package phonezoom

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/CharitonMedia/togavsu-phone-zoom/internal/zoom"
	"github.com/CharitonMedia/togavsu/pkg/modulekit"
	"github.com/google/uuid"
)

func settingSeconds(settings map[string]string, key string) (time.Duration, error) {
	n, err := strconv.Atoi(settings[key])
	if err != nil || n < one {
		return time.Duration(zero), fmt.Errorf("invalid %s", key)
	}
	return time.Duration(n) * second, nil
}

// RunWorker runs on the serve process's background context, never a webhook request.
func (s *Server) RunWorker(ctx context.Context) {
	// Before the first successful core read, use the manifest's interval solely
	// to pace retries of an unavailable settings service. Never duplicate defaults.
	raw, err := packageFS.ReadFile("package/togavsu-module.yaml")
	if err != nil {
		s.c.Log.Printf("phone-zoom: worker manifest: %v", err)
		return
	}
	manifest, err := modulekit.ParseManifest(raw)
	if err != nil {
		s.c.Log.Printf("phone-zoom: worker manifest: %v", err)
		return
	}
	defaults := map[string]string{}
	for _, setting := range manifest.Settings {
		defaults[setting.Key] = setting.Default
	}
	interval, err := settingSeconds(defaults, "inbox_retry_seconds")
	if err != nil {
		s.c.Log.Printf("phone-zoom: worker interval: %v", err)
		return
	}
	smsInterval, err := settingSeconds(defaults, "sms_process_seconds")
	if err != nil {
		s.c.Log.Printf("phone-zoom: worker interval: %v", err)
		return
	}
	// untilFull counts down to the next full pass (calls, meetings, transcripts),
	// which runs on inbox_retry_seconds as before. Between full passes the text
	// processor works only SMS rows, every sms_process_seconds (PRD 9.2).
	untilFull := time.Duration(zero)
	resent := false
	for ctx.Err() == nil {
		// Before any row is worked: once per install, send the lost events again.
		if !resent && s.c.DB != nil {
			n, resendErr := s.ResendLostEvents(ctx)
			if resendErr != nil {
				s.c.Log.Printf("phone-zoom: resend of earlier events: %v", resendErr)
			} else {
				resent = true
				if n > zero {
					s.c.Log.Printf("phone-zoom: sending %d earlier call and meeting deliveries again, once", n)
				}
			}
		}
		settings, err := s.loadSettingsMap(ctx)
		if err == nil {
			var nextInterval, nextSMS time.Duration
			nextInterval, err = settingSeconds(settings, "inbox_retry_seconds")
			if err == nil {
				nextSMS, err = settingSeconds(settings, "sms_process_seconds")
			}
			if err == nil && untilFull > time.Duration(zero) {
				smsInterval = nextSMS
				for ctx.Err() == nil {
					did, processErr := s.processNextInbox(ctx, settings, true)
					if processErr != nil {
						s.c.Log.Printf("phone-zoom: text inbox worker: %v", processErr)
						break
					}
					if !did {
						break
					}
				}
			} else if err == nil {
				interval, smsInterval = nextInterval, nextSMS
				untilFull = interval
				for ctx.Err() == nil {
					did, processErr := s.processNextInbox(ctx, settings, false)
					if processErr != nil {
						s.c.Log.Printf("phone-zoom: inbox worker: %v", processErr)
						break
					}
					if !did {
						break
					}
				}
				for ctx.Err() == nil {
					did, checkErr := s.checkNextTranscript(ctx, settings)
					if checkErr != nil {
						s.c.Log.Printf("phone-zoom: transcript worker: %v", checkErr)
						break
					}
					if !did {
						break
					}
				}
				if s.c.DB != nil {
					if e := s.purgeContractAnswers(ctx); e != nil && ctx.Err() == nil {
						s.c.Log.Printf("phone-zoom: receipt cleanup: %v", e)
					}
					if _, e := s.purgeSMSInbox(ctx, settings); e != nil && ctx.Err() == nil {
						s.c.Log.Printf("phone-zoom: text inbox cleanup: %v", e)
					}
				}
			}
		}
		if err != nil && ctx.Err() == nil {
			s.c.Log.Printf("phone-zoom: worker settings: %v", err)
		}
		// After a failed read untilFull stays at or below zero, so the next wake
		// retries the full pass.
		wait := min(interval, smsInterval)
		if untilFull > time.Duration(zero) {
			wait = min(untilFull, smsInterval)
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		untilFull -= wait
	}
}

// resendLostEventsWork names ResendLostEvents in one_time_work.
const resendLostEventsWork = "resend_lost_events"

// ResendLostEvents makes every call and meeting delivery the module already sent
// due again, once per install, and returns how many. The phone module refused
// those events while it misread the contract event; the core had accepted them,
// so they were marked processed and nothing would send them again. A new row id
// gives each event a new event id, which the core needs: it drops an id it has
// already queued. Texts are left out: they go to the texting module, which read
// them correctly. The phone module matches calls and meetings by Zoom's own ids,
// so one it already has is updated, not doubled. The job and its record commit
// together, so a second call, or a second worker, changes nothing.
func (s *Server) ResendLostEvents(ctx context.Context) (int, error) {
	if s.c.DB == nil {
		return zero, fmt.Errorf("module database unavailable")
	}
	tx, err := s.c.DB.BeginTx(ctx, nil)
	if err != nil {
		return zero, err
	}
	defer tx.Rollback()
	claim, err := tx.ExecContext(ctx, `INSERT INTO one_time_work(name,done_at) VALUES($1,$2) ON CONFLICT(name) DO NOTHING`, resendLostEventsWork, s.now())
	if err != nil {
		return zero, err
	}
	claimed, err := claim.RowsAffected()
	if err != nil {
		return zero, err
	}
	if claimed == int64(zero) {
		return zero, nil
	}
	res, err := tx.ExecContext(ctx, `UPDATE webhook_inbox
SET id = gen_random_uuid(), status = 'received', status_detail = '',
    delivered_count = 0, retry_count = 0, processed_at = NULL, next_attempt_at = $1
WHERE signature_ok AND status = 'processed'
  AND NOT starts_with(event_name, 'phone.sms_')`, s.now())
	if err != nil {
		return zero, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return zero, err
	}
	if err := tx.Commit(); err != nil {
		return zero, err
	}
	return int(n), nil
}

// PurgeSMSInbox deletes text rows older than sms_inbox_days, as the full pass does.
func (s *Server) PurgeSMSInbox(ctx context.Context) (int, error) {
	settings, err := s.loadSettingsMap(ctx)
	if err != nil {
		return zero, err
	}
	return s.purgeSMSInbox(ctx, settings)
}

// purgeSMSInbox deletes text rows (bodies and phone numbers) received more than
// sms_inbox_days ago, with the Zoom attachment addresses they brought. Call
// rows keep their own handling.
func (s *Server) purgeSMSInbox(ctx context.Context, settings map[string]string) (int, error) {
	days, err := strconv.Atoi(settings["sms_inbox_days"])
	if err != nil || days < one {
		return zero, fmt.Errorf("invalid sms_inbox_days")
	}
	if s.c.DB == nil {
		return zero, fmt.Errorf("module database unavailable")
	}
	tx, err := s.c.DB.BeginTx(ctx, nil)
	if err != nil {
		return zero, err
	}
	defer tx.Rollback()
	rows, err := tx.QueryContext(ctx, `DELETE FROM webhook_inbox WHERE starts_with(event_name,'phone.sms_') AND received_at<$1 RETURNING event_name,payload`, s.now().Add(-time.Duration(days)*hoursPerDay))
	if err != nil {
		return zero, err
	}
	var refs []string
	purged := zero
	for rows.Next() {
		var event string
		var raw []byte
		if err := rows.Scan(&event, &raw); err != nil {
			rows.Close()
			return zero, err
		}
		purged++
		var full map[string]any
		if json.Unmarshal(raw, &full) != nil {
			continue
		}
		// The stored payload keeps each attachment's id but not its address, so the
		// refs come from the ids.
		refs = append(refs, zoom.SMSAttachmentRefs(event, full)...)
	}
	if err := rows.Err(); err != nil {
		return zero, err
	}
	rows.Close()
	now := s.now()
	for _, ref := range refs {
		res, err := tx.ExecContext(ctx, `DELETE FROM artifact_locations WHERE ref=$1`, ref)
		if err != nil {
			return zero, err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return zero, err
		}
		// Texting never confirmed this one: media answers expired for it from now on.
		if n > int64(zero) {
			if _, err := tx.ExecContext(ctx, `INSERT INTO sms_media_gone(ref,gone_at) VALUES($1,$2) ON CONFLICT(ref) DO NOTHING`, ref, now); err != nil {
				return zero, err
			}
		}
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM sms_media_gone WHERE gone_at<$1`, now.Add(-time.Duration(days)*hoursPerDay)); err != nil {
		return zero, err
	}
	return purged, tx.Commit()
}

// ProcessNextInbox claims one due row with SKIP LOCKED. Successful pushes are
// checkpointed before retrying remaining events; processed means all pushes succeeded.
func (s *Server) ProcessNextInbox(ctx context.Context) (bool, error) {
	settings, err := s.loadSettingsMap(ctx)
	if err != nil {
		return false, err
	}
	return s.processNextInbox(ctx, settings, false)
}

// ProcessNextSMS claims one due text row only, as the 15-second processor does.
func (s *Server) ProcessNextSMS(ctx context.Context) (bool, error) {
	settings, err := s.loadSettingsMap(ctx)
	if err != nil {
		return false, err
	}
	return s.processNextInbox(ctx, settings, true)
}

func (s *Server) processNextInbox(ctx context.Context, settings map[string]string, smsOnly bool) (bool, error) {
	ctx = context.WithValue(ctx, settingsSnapshotKey{}, settings)
	retry, err := settingSeconds(settings, "inbox_retry_seconds")
	if err != nil {
		return false, err
	}
	transcriptRetry, err := settingSeconds(settings, "transcript_retry_seconds")
	if err != nil {
		return false, err
	}
	if s.c.DB == nil {
		return false, fmt.Errorf("module database unavailable")
	}
	tx, err := s.c.DB.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	var id, event string
	var raw []byte
	var backfilled bool
	var delivered int
	var receivedAt time.Time
	query := `SELECT id,event_name,payload,backfilled,delivered_count,received_at FROM webhook_inbox WHERE status IN ('received','failed') AND next_attempt_at<=$1 ORDER BY received_at,id FOR UPDATE SKIP LOCKED LIMIT 1`
	if smsOnly {
		query = `SELECT id,event_name,payload,backfilled,delivered_count,received_at FROM webhook_inbox WHERE status IN ('received','failed') AND next_attempt_at<=$1 AND starts_with(event_name,'phone.sms_') ORDER BY received_at,id FOR UPDATE SKIP LOCKED LIMIT 1`
	}
	err = tx.QueryRowContext(ctx, query, s.now()).Scan(&id, &event, &raw, &backfilled, &delivered, &receivedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var full map[string]any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&full); err != nil {
		return false, err
	}
	sms := zoom.IsSMSEvent(event)
	events := zoom.MapEvents(event, full)
	locations := zoom.ArtifactURLs(event, full)
	var pushErr error
	failDetail := "Core event delivery failed; retry scheduled."
	if sms {
		// A group text lists outside numbers beside the firm's; the firm's
		// SMS-enabled numbers pick out which one it came in on.
		var isFirm func(string) bool
		if zoom.GroupText(event, full) {
			numbers, err := s.SMSNumbers(ctx)
			if err != nil {
				pushErr = fmt.Errorf("listing the firm's texting numbers: %w", err)
				failDetail = "Zoom's texting numbers couldn't be read; retry scheduled."
			}
			firm := map[string]bool{}
			for _, n := range numbers {
				firm[n.E164] = true
			}
			isFirm = func(e164 string) bool { return firm[e164] }
		}
		events = zoom.MapSMSEventsFor(event, full, isFirm)
		// The inbox stores a text without its attachment addresses, which went to
		// artifact_locations when it arrived; a row stored before that change still
		// carries them, and they're kept here as before.
		locations = zoom.SMSAttachmentURLs(event, full)
		if pushErr != nil {
			events = nil
		}
		record, err := carrierRecordOf(ctx, tx, id)
		if err != nil {
			return false, err
		}
		withCarrierRecord(events, record, receivedAt)
	}
	if backfilled {
		events = []zoom.ContractEvent{{Type: "call.completed", Data: full}}
	}
	for ref, location := range locations {
		if _, err := tx.ExecContext(ctx, `INSERT INTO artifact_locations(ref,download_url)VALUES($1,$2) ON CONFLICT(ref) DO UPDATE SET download_url=EXCLUDED.download_url`, ref, location); err != nil {
			return false, err
		}
	}
	for pushErr == nil && delivered < len(events) {
		ev := events[delivered]
		if sms {
			// The id comes from Zoom's message id, so a message Zoom delivers twice
			// is one event at the core and at texting (MOD-ZSM-02).
			eventID := uuid.NewSHA1(uuid.NameSpaceOID, []byte(ID+":sms:"+ev.Key)).String()
			if pushErr = s.pushBindingEvent(ctx, zoom.SMSContract, ev.Type, ev.Data, eventID); pushErr != nil {
				break
			}
			delivered++
			continue
		}
		contract := phoneContract
		if strings.HasPrefix(ev.Type, "meeting.") {
			contract = meetingsContract
		}
		if pushErr = s.pushContractEvent(ctx, contract, ev.Type, ev.Data, uuid.NewSHA1(uuid.NameSpaceOID, []byte(id+":"+strconv.Itoa(delivered))).String()); pushErr != nil {
			break
		}
		if ev.Type == "voicemail.ready" {
			if ref, ok := ev.Data["transcript_ref"].(string); ok && ref != "" && s.voicemailTranscriptPending(ctx, ref) {
				data, err := json.Marshal(ev.Data)
				if err != nil {
					return false, err
				}
				if _, err := tx.ExecContext(ctx, `INSERT INTO pending_transcripts(ref,event_data,next_check_at)VALUES($1,$2::jsonb,$3) ON CONFLICT(ref) DO NOTHING`, ref, string(data), s.now().Add(transcriptRetry)); err != nil {
					return false, err
				}
			}
		}
		delivered++
	}
	status, detail := "processed", ""
	retries := zero
	var processed any = s.now()
	if pushErr != nil {
		status = "failed"
		retries = one
		detail = failDetail
		processed = nil
		s.c.Log.Printf("phone-zoom: contract push: %v", pushErr)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE webhook_inbox SET status=$2,status_detail=$3,processed_at=$4,delivered_count=$5,retry_count=retry_count+$7,next_attempt_at=$6 WHERE id=$1`, id, status, detail, processed, delivered, s.now().Add(retry), retries); err != nil {
		return false, err
	}
	if status == "processed" {
		// The carrier record has gone out in the event: it isn't kept.
		if _, err := tx.ExecContext(ctx, `DELETE FROM carrier_records WHERE inbox_id=$1`, id); err != nil {
			return false, err
		}
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return true, nil
}

// withCarrierRecord adds the row's carrier record (or null) to each texting event,
// and the webhook's receive time where Zoom gave no time of its own: received_at
// on message.received and status_at on message.status, in RFC 3339 UTC.
func withCarrierRecord(events []zoom.ContractEvent, record json.RawMessage, receivedAt time.Time) {
	hookTime := receivedAt.UTC().Format(time.RFC3339Nano)
	for _, ev := range events {
		ev.Data["carrier_record"] = record
		for _, key := range []string{"received_at", "status_at"} {
			if at, ok := ev.Data[key]; ok && at == "" {
				ev.Data[key] = hookTime
			}
		}
	}
}

// CheckNextTranscript polls one pending voicemail and re-emits its provider ids
// when Zoom marks it ready. Unknown statuses stay pending; 999 is terminal none.
func (s *Server) CheckNextTranscript(ctx context.Context) (bool, error) {
	settings, err := s.loadSettingsMap(ctx)
	if err != nil {
		return false, err
	}
	return s.checkNextTranscript(ctx, settings)
}

func (s *Server) checkNextTranscript(ctx context.Context, settings map[string]string) (bool, error) {
	ctx = context.WithValue(ctx, settingsSnapshotKey{}, settings)
	interval, err := settingSeconds(settings, "transcript_retry_seconds")
	if err != nil {
		return false, err
	}
	if s.c.DB == nil {
		return false, fmt.Errorf("module database unavailable")
	}
	tx, err := s.c.DB.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	var ref string
	var raw []byte
	err = tx.QueryRowContext(ctx, `SELECT ref,event_data FROM pending_transcripts WHERE next_check_at<=$1 ORDER BY next_check_at FOR UPDATE SKIP LOCKED LIMIT 1`, s.now()).Scan(&ref, &raw)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	vm, fetchErr := s.GetVoicemail(ctx, strings.TrimPrefix(ref, "voicemail:"))
	completed := voicemailExpired(fetchErr) || (fetchErr == nil && vm.Transcription.Status == transcriptionNone)
	if fetchErr == nil && vm.Transcription.Status == transcriptionReady {
		var data map[string]any
		if err := json.Unmarshal(raw, &data); err != nil {
			return false, err
		}
		fetchErr = s.pushContractEvent(ctx, phoneContract, "voicemail.ready", data, uuid.NewSHA1(uuid.NameSpaceOID, []byte("transcript-ready:"+ref)).String())
		completed = fetchErr == nil
	}
	if completed {
		_, err = tx.ExecContext(ctx, `DELETE FROM pending_transcripts WHERE ref=$1`, ref)
	} else {
		_, err = tx.ExecContext(ctx, `UPDATE pending_transcripts SET next_check_at=$2,retry_count=retry_count+1 WHERE ref=$1`, ref, s.now().Add(interval))
	}
	if err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	if fetchErr != nil {
		s.c.Log.Printf("phone-zoom: voicemail transcript retry failed: %v", fetchErr)
	}
	return true, nil
}

// A missing voicemail is terminal, just like an explicitly absent transcript.
func voicemailExpired(err error) bool {
	var ze *zoomAPIError
	return errors.As(err, &ze) && (ze.Status == http.StatusNotFound || ze.Status == http.StatusGone)
}

func (s *Server) voicemailTranscriptPending(ctx context.Context, ref string) bool {
	vm, err := s.GetVoicemail(ctx, strings.TrimPrefix(ref, "voicemail:"))
	if voicemailExpired(err) {
		return false
	}
	// An outage leaves the unknown status pending, so the event survives it.
	return err != nil || (vm.Transcription.Status != transcriptionReady && vm.Transcription.Status != transcriptionNone)
}
