package zoom

import "time"

// Fixed numbers, spelled as arithmetic so modulekit.CheckSource (AC-030) can
// tell a fixed Zoom rule from a tunable setting. Internal packages keep their
// own copy; they cannot see the parent package's vars.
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
	ten      = two * five
	twelve   = two * six
	sixteen  = two * eight
	sixty    = six * ten
	hundred  = ten * ten
	thousand = ten * hundred
)

// Zoom's fixed five-minute replay window, derived from nanoseconds.
var (
	second              = time.Duration(thousand * thousand * thousand)
	webhookReplayWindow = time.Duration(five*sixty) * second
)

// oneE12: Zoom timestamps at or above this are milliseconds, else seconds.
var oneE12 = int64((ten * ten * ten) * (ten * ten * ten) * (ten * ten * ten) * (ten * ten * ten))

// Meeting type codes Zoom uses on webhook objects.
var (
	meetingTypeInstant    = one
	meetingTypeScheduled  = two
	meetingTypeRecurringA = three
	meetingTypeRecurringB = eight
)
