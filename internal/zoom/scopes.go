package zoom

// AdminScopes is exactly the least-privilege set for this module's REST calls.
var AdminScopes = []string{
	"phone:read:recording_transcript:admin",         // GET /phone/recording_transcript/download/{id}.
	"phone:read:call_recording:admin",               // Download stored phone recording audio URLs.
	"phone:read:voicemail:admin",                    // GET /phone/voice_mails/{id}, including audio and transcription.
	"user:read:list_users:admin",                    // GET /users for staff mapping.
	"phone:read:list_call_logs:admin",               // GET /phone/call_history for paginated backfill.
	"meeting:read:summary:admin",                    // GET /meetings/{uuid}/meeting_summary.
	"meeting:write:meeting:admin",                   // POST /users/{id}/meetings for booking links.
	"cloud_recording:read:meeting_transcript:admin", // GET /meetings/{uuid}/recordings and its transcript download.
}

// EventScopes are the read scopes the webhook event subscriptions need, taken
// from Unified's live grant (zoom-integration skill): call log events, meeting
// events, and cloud recording events and their files.
var EventScopes = []string{
	"phone:read:call_log:admin",            // phone.callee/caller_call_log_completed.
	"meeting:read:meeting:admin",           // meeting.started/ended and participant events.
	"cloud_recording:read:recording:admin", // recording.completed and its recording files.
}

// WebhookEvents are the Zoom events to subscribe on the app (spec 10.2).
var WebhookEvents = []string{
	"phone.callee_call_log_completed",
	"phone.caller_call_log_completed",
	"phone.voicemail_received",
	"phone.recording_completed",
	"meeting.started",
	"meeting.ended",
	"meeting.participant_joined",
	"meeting.participant_left",
	"recording.completed",
}

// WebhookPath is where the core serves this module's public Zoom webhook.
const WebhookPath = "/hooks/" + ProviderID + "/zoom"
