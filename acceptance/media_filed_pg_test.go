package acceptance

import (
	"bytes"
	"context"
	"encoding/base64"
	"net/http"
	"testing"
	"time"

	phonezoom "github.com/CharitonMedia/togavsu-phone-zoom"
	"github.com/CharitonMedia/togavsu-phone-zoom/internal/zoom"
	"github.com/google/uuid"
)

// receiveAttachment sends a signed phone.sms_received with one attachment, works the
// text processor and returns the attachment's media_ref once the event is out.
func (k *kit) receiveAttachment(id string, png []byte, events int) string {
	k.t.Helper()
	att := map[string]any{"id": id, "name": id + ".png", "size": len(png), "type": "PNG", "download_url": k.fake.SMSAttachmentURL(id)}
	k.want(k.postZoomSigned(smsWebhook("phone.sms_received", inboundObject(k, "msg-"+id, att), time.Now().UnixMilli())), http.StatusOK)
	k.fake.SetSMSAttachment(id, "image/png", png)
	k.drainSMS()
	got := k.waitSMS(zoom.SMSEventReceived, events)
	refs, _ := got[events-1]["data"].(map[string]any)["media_refs"].([]any)
	if len(refs) != 1 {
		k.t.Fatalf("media_refs: %v", got[events-1])
	}
	return refs[0].(string)
}

func wantAttachment(t *testing.T, env map[string]any, png []byte) {
	t.Helper()
	media := result(t, env)
	got, _ := media["bytes_base64"].(string)
	body, err := base64.StdEncoding.DecodeString(got)
	if err != nil || !bytes.Equal(body, png) {
		t.Fatalf("media did not answer with the attachment: %v", env)
	}
}

// A lost media answer loses nothing: a replay of the same request_id, and any later
// call, still answers with the attachment until texting confirms with media_filed.
// After media_filed the address is gone and media answers expired, a replay included.
func TestSMSMediaKeptUntilMediaFiled(t *testing.T) {
	k := installedSMS(t)
	png := []byte("\x89PNG\r\n\x1a\nsynthetic-kept-photo")
	ref := k.receiveAttachment("att-kept", png, 1)

	requestID := uuid.NewString()
	wantAttachment(t, k.smsCall("media", requestID, map[string]any{"media_ref": ref}), png)
	// The answer is lost on the way: texting tries the same request again, then a new one.
	wantAttachment(t, k.smsCall("media", requestID, map[string]any{"media_ref": ref}), png)
	wantAttachment(t, k.smsCall("media", uuid.NewString(), map[string]any{"media_ref": ref}), png)
	if k.moduleCount(`SELECT count(*) FROM artifact_locations WHERE ref=$1`, ref) != 1 {
		t.Fatal("the attachment address went before media_filed")
	}

	filed := result(t, k.smsCall("media_filed", uuid.NewString(), map[string]any{"media_ref": ref}))
	if len(filed) != 0 {
		t.Fatalf("media_filed result %v", filed)
	}
	if k.moduleCount(`SELECT count(*) FROM artifact_locations WHERE ref=$1`, ref) != 0 ||
		k.moduleCount(`SELECT count(*) FROM sms_media_gone WHERE ref=$1`, ref) != 1 {
		t.Fatal("media_filed kept the attachment address")
	}
	for _, id := range []string{requestID, uuid.NewString()} {
		if env := k.smsCall("media", id, map[string]any{"media_ref": ref}); errorCode(env) != "expired" {
			t.Fatalf("media after media_filed (request %s): %v", id, env)
		}
	}
}

// media_filed is idempotent: a repeat, a ref the module never gave out, a ref that is
// not a text attachment and a ref the purge already removed all answer ok, and none
// of them touches anything else.
func TestSMSMediaFiledIdempotent(t *testing.T) {
	k := installedSMS(t)
	keepRef := k.receiveAttachment("att-repeat", []byte("\x89PNG\r\n\x1a\nrepeat"), 1)
	sweptRef := k.receiveAttachment("att-swept", []byte("\x89PNG\r\n\x1a\nswept"), 2)
	if _, err := k.ModuleDB(phonezoom.ID).Exec(`INSERT INTO artifact_locations(ref,download_url) VALUES('voicemail:vm-kept',$1)`, k.fake.URL+"/voicemail/vm-kept"); err != nil {
		t.Fatal(err)
	}

	for i := 0; i < 2; i++ {
		result(t, k.smsCall("media_filed", uuid.NewString(), map[string]any{"media_ref": keepRef}))
	}
	result(t, k.smsCall("media_filed", uuid.NewString(), map[string]any{"media_ref": zoom.SMSAttachmentRefPrefix + "att-never"}))
	result(t, k.smsCall("media_filed", uuid.NewString(), map[string]any{"media_ref": "voicemail:vm-kept"}))
	if k.moduleCount(`SELECT count(*) FROM artifact_locations WHERE ref='voicemail:vm-kept'`) != 1 {
		t.Fatal("media_filed removed a voicemail address")
	}
	if k.moduleCount(`SELECT count(*) FROM sms_media_gone`) != 1 {
		t.Fatal("media_filed noted a ref it never held")
	}
	if env := k.smsCall("media", uuid.NewString(), map[string]any{"media_ref": zoom.SMSAttachmentRefPrefix + "att-never"}); errorCode(env) != "not_found" {
		t.Fatalf("unknown ref: %v", env)
	}

	// The purge removes the other address, which texting never confirmed.
	if _, err := k.ModuleDB(phonezoom.ID).Exec(`UPDATE webhook_inbox SET received_at=now()-interval '31 days' WHERE event_name='phone.sms_received'`); err != nil {
		t.Fatal(err)
	}
	if _, err := k.server.PurgeSMSInbox(context.Background()); err != nil {
		t.Fatal(err)
	}
	result(t, k.smsCall("media_filed", uuid.NewString(), map[string]any{"media_ref": sweptRef}))
	if env := k.smsCall("media_filed", uuid.NewString(), map[string]any{"media_ref": ""}); errorCode(env) != "invalid_input" {
		t.Fatalf("empty ref: %v", env)
	}
	for _, ref := range []string{keepRef, sweptRef} {
		if env := k.smsCall("media", uuid.NewString(), map[string]any{"media_ref": ref}); errorCode(env) != "expired" {
			t.Fatalf("media for %s: %v", ref, env)
		}
	}
}

// The sms_inbox_days purge still lets go of an attachment texting never confirmed,
// after which media answers expired; a younger one stays. The note that it went is
// itself dropped after another sms_inbox_days.
func TestSMSPurgeLetsGoOfUnconfirmedAttachment(t *testing.T) {
	k := installedSMS(t)
	oldPNG := []byte("\x89PNG\r\n\x1a\nold-photo")
	oldRef := k.receiveAttachment("att-old", oldPNG, 1)
	youngPNG := []byte("\x89PNG\r\n\x1a\nyoung-photo")
	youngRef := k.receiveAttachment("att-young", youngPNG, 2)
	if _, err := k.ModuleDB(phonezoom.ID).Exec(`UPDATE webhook_inbox SET received_at=now()-interval '31 days' WHERE payload::text LIKE '%msg-att-old%'`); err != nil {
		t.Fatal(err)
	}
	if n, err := k.server.PurgeSMSInbox(context.Background()); err != nil || n != 1 {
		t.Fatalf("purged %d, %v", n, err)
	}
	if env := k.smsCall("media", uuid.NewString(), map[string]any{"media_ref": oldRef}); errorCode(env) != "expired" {
		t.Fatalf("old attachment: %v", env)
	}
	wantAttachment(t, k.smsCall("media", uuid.NewString(), map[string]any{"media_ref": youngRef}), youngPNG)

	if _, err := k.ModuleDB(phonezoom.ID).Exec(`UPDATE sms_media_gone SET gone_at=now()-interval '31 days'`); err != nil {
		t.Fatal(err)
	}
	if _, err := k.server.PurgeSMSInbox(context.Background()); err != nil {
		t.Fatal(err)
	}
	if k.moduleCount(`SELECT count(*) FROM sms_media_gone`) != 0 {
		t.Fatal("the note that the attachment went was kept past sms_inbox_days")
	}
}

// too_large compares the encoded answer, base64 and JSON envelope included, with the
// core's contract limit. An attachment just under the limit in raw bytes is too large
// once encoded; one whose whole answer fits is still served.
func TestSMSMediaTooLargeOnEncodedSize(t *testing.T) {
	k := installedSMS(t)
	const limit = 12000
	k.Admin.Must(http.StatusOK, "PATCH", "/api/v1/settings/modules.contract_call_max_bytes", map[string]any{"value": limit})
	big := append([]byte("\x89PNG\r\n\x1a\n"), bytes.Repeat([]byte("b"), limit-108)...)
	bigRef := k.receiveAttachment("att-big", big, 1)
	if env := k.smsCall("media", uuid.NewString(), map[string]any{"media_ref": bigRef}); errorCode(env) != "too_large" {
		t.Fatalf("attachment over the limit once encoded: %v", env)
	}
	small := append([]byte("\x89PNG\r\n\x1a\n"), bytes.Repeat([]byte("s"), 6000)...)
	smallRef := k.receiveAttachment("att-small", small, 2)
	wantAttachment(t, k.smsCall("media", uuid.NewString(), map[string]any{"media_ref": smallRef}), small)
}
