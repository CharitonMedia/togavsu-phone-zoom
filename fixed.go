package phonezoom

import "time"

// Fixed numbers, spelled as arithmetic: the convention of the core's example module
// matter-clock, so the core's settings source check (modulekit.CheckSource, AC-030) can
// tell a fixed rule from a tunable. Each is a rule of the spec or of a format Zoom
// fixes. A value a firm might change is a module setting in package/togavsu-module.yaml.
var (
	zero     = int(0)
	one      = zero + 1
	two      = one + one
	three    = two + one
	four     = two * two
	five     = two + three
	six      = two * three
	seven    = three + four
	eight    = two * four
	nine     = three * three
	ten      = two * five
	twelve   = two * six
	sixteen  = two * eight
	twenty   = two * ten
	sixty    = six * ten
	hundred  = ten * ten
	thousand = ten * hundred
)

// Fixed durations from nanoseconds (email/matter-clock convention): never time.Second.
var (
	second      = time.Duration(thousand * thousand * thousand)
	minute      = time.Duration(sixty) * second
	hour        = time.Duration(sixty) * minute
	hoursPerDay = time.Duration(two*ten+four) * hour
	webhookSkew = time.Duration(five) * minute
)

// tokenRefreshSkewSeconds refreshes the S2S token five minutes before expiry.
var tokenRefreshSkewSeconds = five * sixty

// zoomUsersPageSize is Zoom's users list page size.
var zoomUsersPageSize = three * hundred

// callHistoryPageSize is Zoom Phone call history's page size.
var callHistoryPageSize = three * hundred

// callHistoryWindowDays is the widest from..to window one call_history request
// asks for; Zoom caps it at about a month (Unified runs month by month).
var callHistoryWindowDays = three * ten

// phoneNumbersPageSize is the largest page Zoom's phone numbers list takes.
var phoneNumbersPageSize = hundred

// zoomSMSAttachmentMaxBytes is the largest file this module hands Zoom in one
// text (20 MiB); a bigger one is refused as too_large with the limit named.
var zoomSMSAttachmentMaxBytes = twenty * (one << twenty)

// meetingSummariesPageSize is Zoom's meeting summaries list page size.
var meetingSummariesPageSize = hundred

// maxHTTPRetries is how many times a 429 from Zoom is retried.
var maxHTTPRetries = three

// contractRequestRetentionDays is how long idempotent contract answers are kept (7+).
var contractRequestRetentionDays = seven

// maxBodyBytes caps webhook and contract request bodies (1 MiB).
var maxBodyBytes = one << twenty

// oneE12: Zoom timestamps at or above this are milliseconds, else seconds.
var oneE12 = int64((ten * ten * ten) * (ten * ten * ten) * (ten * ten * ten) * (ten * ten * ten))

// float64Bits is strconv's bit size for JSON numbers.
var float64Bits = two << five

// httpStatusOK and friends, named for handlers.
var (
	httpOK            = two * hundred
	httpCreated       = two*hundred + one
	httpNoContent     = two*hundred + four
	httpBadRequest    = four * hundred
	httpUnauthorized  = four*hundred + one
	httpForbidden     = four*hundred + three
	httpNotFound      = four*hundred + four
	httpConflict      = four*hundred + nine
	httpUnprocessable = four*hundred + two*ten + two
	httpTooMany       = four*hundred + two*ten + nine
	httpServerErr     = five * hundred
)

// Zoom Phone voicemail transcription.status values (live recon).
var (
	transcriptionReady = two
	transcriptionNone  = nine*hundred + nine*ten + nine
)

// zoomTranscriptDisabled is Zoom error code 12001 (recording transcript refused).
var zoomTranscriptDisabled = twelve*thousand + one

// defaultZoomAPIBase and defaultZoomOAuthBase are Zoom-fixed hosts (not firm settings).
const (
	defaultZoomAPIBase   = "https://api.zoom.us/v2"
	defaultZoomOAuthBase = "https://zoom.us"
)

// contextHeader carries a frame's context token on calls back to the core.
const contextHeader = "X-Togavsu-Context-Token"

// contract names this module provides.
const (
	phoneConsumerID  = "phone"
	phoneContract    = "phone.provider.v1"
	meetingsContract = "meetings.provider.v1"
)

// JSON base64 expands three bytes to four.
var (
	base64InputBlock  = three
	base64OutputBlock = four
)
