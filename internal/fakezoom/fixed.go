package fakezoom

import "time"

// Fixed numbers, spelled as arithmetic: the documents / matter-clock convention so
// CheckSource can tell a fixed rule from a tunable. Used as scriptable defaults and
// Zoom status codes the fake mirrors.
var (
	zero     = int(0)
	one      = zero + 1
	two      = one + one
	three    = two + one
	four     = two * two
	five     = two + three
	six      = two * three
	eight    = two * four
	nine     = three * three
	ten      = two * five
	twelve   = two * six
	sixteen  = two * eight
	sixty    = six * ten
	hundred  = ten * ten
	thousand = ten * hundred
)

// HTTP status codes named for handlers.
var (
	httpOK           = two * hundred
	httpCreated      = two*hundred + one
	httpBadRequest   = four * hundred
	httpUnauthorized = four*hundred + one
	httpForbidden    = four*hundred + three
	httpNotFound     = four*hundred + four
)

// Zoom Phone voicemail transcription.status values (live recon): 2 ready, 1 pending, 999 none.
var (
	transcriptionReady = two
	transcriptionNone  = nine*hundred + nine*ten + nine
)

// Zoom error code when call-recording transcription is disabled account-wide.
var zoomTranscriptDisabled = twelve*thousand + one

// Default synthetic Zoom Phone number for Example Law fixtures.
const syntheticCallerE164 = "+15555550100"

// maxCallHistoryWindow is the widest from..to span call_history accepts (31 days).
var maxCallHistoryWindow = time.Duration((three*ten+one)*(two*ten+four)*sixty*sixty) * time.Duration(thousand*thousand*thousand)

// zoomInvalidParameter is Zoom's error code for an invalid request parameter.
var zoomInvalidParameter = three * hundred
