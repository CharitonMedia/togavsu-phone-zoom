package acceptance

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"reflect"
	"testing"
	"time"

	phonezoom "github.com/CharitonMedia/togavsu-phone-zoom"
	"github.com/google/uuid"
)

type inboxRow struct {
	id, status   string
	delivered    int
	processedSet bool
	next         time.Time
}

func (k *kit) inboxRow(deliveryKey string) inboxRow {
	k.t.Helper()
	var row inboxRow
	var processed *time.Time
	if err := k.ModuleDB(phonezoom.ID).QueryRow(`SELECT id::text,status,delivered_count,processed_at,next_attempt_at FROM webhook_inbox WHERE delivery_key=$1`, deliveryKey).
		Scan(&row.id, &row.status, &row.delivered, &processed, &row.next); err != nil {
		k.t.Fatalf("inbox row %s: %v", deliveryKey, err)
	}
	row.processedSet = processed != nil
	return row
}

// After an upgrade the worker sends again, once, the call and meeting events the
// module already sent, each with a new event id and the same data. A text, a
// dismissed delivery and a row still waiting are left as they were.
func TestResendOfLostCallAndMeetingEventsRunsOnce(t *testing.T) {
	k := installed(t)
	k.needs("CORE-07", "CORE-31")
	k.cons.Clear()
	// The running worker does the job on its own, before it works any row. On this
	// new install there was nothing to send again.
	for k.moduleCount(`SELECT count(*) FROM one_time_work WHERE name='resend_lost_events'`) != 1 {
		time.Sleep(20 * time.Millisecond)
	}

	call, err := json.Marshal(zoomEvent("phone.callee_call_log_completed", map[string]any{
		"user_id": "zu_jordan_testwell",
		"call_logs": []any{map[string]any{
			"id": "log-resend", "call_id": "call-resend", "direction": "inbound",
			"result": "Call connected", "caller_number": "+15555550100", "caller_name": "Avery Sample",
			"date_time": "2026-09-01T14:00:00Z", "call_end_time": "2026-09-01T14:01:00Z",
			"duration": float64(60), "has_voicemail": false,
		}},
	}))
	if err != nil {
		t.Fatal(err)
	}
	ended := meetingObject()
	ended["end_time"], ended["duration"] = "2026-09-01T15:30:00Z", float64(30)
	meeting, err := json.Marshal(zoomEvent("meeting.ended", ended))
	if err != nil {
		t.Fatal(err)
	}
	k.want(k.postZoomSigned(call), http.StatusOK)
	k.want(k.postZoomSigned(meeting), http.StatusOK)
	k.deliverAndWait(t, 2)
	for k.moduleCount(`SELECT count(*) FROM webhook_inbox WHERE status='processed'`) != 2 {
		time.Sleep(20 * time.Millisecond)
	}
	// From here the test drives the inbox itself.
	k.stopWorker()
	first := k.cons.Events()
	if len(first) != 2 {
		t.Fatalf("want the call and the meeting sent once before the migration; got %v", first)
	}

	db := k.ModuleDB(phonezoom.ID)
	var sentIDs []string
	rows, err := db.Query(`SELECT id::text FROM webhook_inbox WHERE status='processed'`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			t.Fatal(err)
		}
		sentIDs = append(sentIDs, id)
	}
	if err := rows.Close(); err != nil {
		t.Fatal(err)
	}

	now := time.Now().UTC()
	later := now.Add(time.Hour).Truncate(time.Microsecond)
	seed := func(key, event string, signatureOK bool, status string, next time.Time, processed any) {
		t.Helper()
		payload, err := json.Marshal(zoomEvent(event, map[string]any{"id": key}))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`INSERT INTO webhook_inbox(id,delivery_key,received_at,event_name,signature_ok,status,payload,delivered_count,next_attempt_at,processed_at) VALUES($1,$2,$3,$4,$5,$6,$7::jsonb,$8,$9,$10)`,
			uuid.NewString(), key, now, event, signatureOK, status, string(payload), 1, next, processed); err != nil {
			t.Fatal(err)
		}
	}
	seed("seed-text", "phone.sms_received", true, "processed", now, now)
	seed("seed-dismissed", "phone.callee_call_log_completed", false, "dismissed", now, nil)
	// A dismissed delivery marked processed by hand still has no verified signature.
	seed("seed-unverified", "phone.callee_call_log_completed", false, "processed", now, now)
	seed("seed-waiting", "meeting.started", true, "received", later, nil)
	before := map[string]inboxRow{}
	for _, key := range []string{"seed-text", "seed-dismissed", "seed-unverified", "seed-waiting"} {
		before[key] = k.inboxRow(key)
	}

	// An upgrade finds the inbox as it is now, with the job not yet done.
	if _, err := db.Exec(`DELETE FROM one_time_work`); err != nil {
		t.Fatal(err)
	}
	if n, err := k.server.ResendLostEvents(context.Background()); err != nil || n != 2 {
		t.Fatalf("resend made %d deliveries due (%v), want the call and the meeting", n, err)
	}
	for key, was := range before {
		if got := k.inboxRow(key); !got.next.Equal(was.next) || got.id != was.id || got.status != was.status || got.delivered != was.delivered || got.processedSet != was.processedSet {
			t.Fatalf("the resend changed %s: %+v, was %+v", key, got, was)
		}
	}
	if n := k.moduleCount(`SELECT count(*) FROM webhook_inbox WHERE status='received' AND delivered_count=0 AND retry_count=0 AND processed_at IS NULL AND status_detail='' AND signature_ok AND next_attempt_at<=now()`); n != 2 {
		t.Fatalf("the resend left %d rows due, want the call and the meeting", n)
	}
	for _, id := range sentIDs {
		if k.moduleCount(`SELECT count(*) FROM webhook_inbox WHERE id=$1`, id) != 0 {
			t.Fatal("a resent row kept its id, so its event id would repeat and the core would drop it")
		}
	}

	for {
		worked, err := k.server.ProcessNextInbox(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if !worked {
			break
		}
	}
	k.deliverAndWait(t, 4)
	events := k.cons.Events()
	if len(events) != 4 {
		t.Fatalf("want exactly the call and the meeting sent again; got %d events: %v", len(events), events)
	}
	for _, sent := range first {
		var again map[string]any
		for _, ev := range events[2:] {
			if ev["event"] == sent["event"] {
				again = ev
			}
		}
		if again == nil {
			t.Fatalf("%v was not sent again: %v", sent["event"], events[2:])
		}
		if again["contract"] != sent["contract"] || !reflect.DeepEqual(again["data"], sent["data"]) {
			t.Fatalf("%v was sent again with different data:\n%v\nwas\n%v", sent["event"], again, sent)
		}
		if again["event_id"] == sent["event_id"] || fmt.Sprint(again["event_id"]) == "" {
			t.Fatalf("%v was sent again under the same event id %v", sent["event"], sent["event_id"])
		}
	}
	// The seeded rows were not sent, and nothing is left to send.
	for key, was := range before {
		if got := k.inboxRow(key); got.id != was.id || got.status != was.status {
			t.Fatalf("%s was sent or changed after the resend: %+v, was %+v", key, got, was)
		}
	}
	if k.moduleCount(`SELECT count(*) FROM webhook_inbox WHERE status='processed' AND signature_ok AND NOT starts_with(event_name,'phone.sms_')`) != 2 {
		t.Fatal("the resent call and meeting are not marked processed again")
	}
	if worked, err := k.server.ProcessNextInbox(context.Background()); err != nil || worked {
		t.Fatalf("the inbox still had work after the resend: %v %v", worked, err)
	}
	// It runs once: a second call, as after a restart, makes nothing due.
	if n, err := k.server.ResendLostEvents(context.Background()); err != nil || n != 0 {
		t.Fatalf("a second resend made %d deliveries due (%v)", n, err)
	}
	if worked, err := k.server.ProcessNextInbox(context.Background()); err != nil || worked {
		t.Fatalf("a second resend left work in the inbox: %v %v", worked, err)
	}
	k.DeliverEvents()
	if k.cons.Count() != 4 {
		t.Fatalf("events were sent more than once more: %d", k.cons.Count())
	}
}
