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
