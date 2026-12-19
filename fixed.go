package texting

import "time"

// Protocol limits are fixed; firm preferences are manifest settings.
var (
	zero               = int(0)
	one                = zero + 1
	two                = one + one
	three              = two + one
	ten                = (two + two + one) * two
	hundred            = ten * ten
	thousand           = hundred * ten
	webhookSkewSeconds = three * hundred
	maxBodyBytes       = (two * two) << (ten + ten - two)
	httpClientFloor    = (two + two) * hundred
	timelineChars      = (ten + two + two) * ten
	listLimit          = hundred * two
	inboxBatch         = hundred
	secondsPerMinute   = (ten - two - two) * ten
	minutesPerHour     = secondsPerMinute
	hoursPerDay        = (ten + two) * two
	// processEverySeconds is Unified's inbox processor interval.
	processEverySeconds = (ten + two + three)
	contractKeepDays    = (ten - three)
	// linkMarkPrefix is how many leading bytes of a share link's form a mark keeps: the
	// scheme and its separator (such as "https://" or "https%3A"), which name no file.
	linkMarkPrefix = two * two * two
	// alreadyFiledScan is the most candidates alreadyFiled reads the versions of in one try.
	alreadyFiledScan = ten*two + two + three
)

var (
	nanosPerSecond = time.Duration(thousand * thousand * thousand)
	oneMinute      = nanosPerSecond * time.Duration(secondsPerMinute)
	oneHour        = oneMinute * time.Duration(minutesPerHour)
	oneDay         = oneHour * time.Duration(hoursPerDay)
	// layoutWait is the longest a screen waits for the core to answer the viewer's
	// arrangement. Past it the screen draws its panels in the manifest's order with no
	// setup bar, so a core that takes the call and never answers can't hold a screen
	// open. It bounds only the layout read, never the screen's data reads.
	layoutWait = nanosPerSecond * time.Duration(three)
)

const (
	contractProvider = "sms.provider.v1"
	contractSend     = "sms.send.v1"

	roleAdmin    = "admin"
	roleAttorney = "attorney"
	roleStaff    = "staff"

	stateOpen      = "open"
	stateTriage    = "triage"
	stateDone      = "done"
	stateNotClient = "not_client"

	matterOpen   = "open"
	matterOnHold = "on_hold"

	// Core payment plan statuses a plan notice checks before it goes.
	planOffered = "offered"
	planActive  = "active"
	planPastDue = "past_due"

	// An inbound text's follow-up work, and the keyword reply it owes.
	inboundPending = "pending"
	replyStop      = "stop"
	replyStart     = "start"
	replyHelp      = "help"

	consentNone      = "none"
	consentOptedIn   = "opted_in"
	consentOptedOut  = "opted_out"
	sourceStaff      = "staff"
	sourceIntake     = "intake"
	sourceInbound    = "inbound_text"
	sourcePortal     = "portal"
	sourceKeyword    = "keyword"
	statusReceived   = "received"
	statusHeld       = "held"
	statusScheduled  = "scheduled"
	statusSending    = "sending"
	statusQueued     = "queued"
	statusSent       = "sent"
	statusDelivered  = "delivered"
	statusFailed     = "failed"
	statusUndeliver  = "undelivered"
	statusCancelled  = "cancelled"
	kindMessage      = "message"
	kindReminder     = "reminder"
	kindLinkNotice   = "link_notice"
	kindAutoReply    = "auto_reply"
	byContact        = "contact"
	byUser           = "user"
	byModule         = "module"
	byReminder       = "reminder"
	bySystem         = "system"
	holdNoConsent    = "no_consent"
	holdQuiet        = "quiet_hours"
	mediaPending     = "pending"
	mediaStaged      = "staged"
	mediaFiled       = "filed"
	mediaAttached    = "attached"
	mediaExpired     = "expired"
	mediaFailed      = "failed"
	mediaReleased    = "released"
	reminderEvent    = "event"
	reminderInvoice  = "invoice"
	reminderInvSent  = "invoice_sent"
	reminderPlanOff  = "plan_offered"
	reminderPlanFail = "plan_failed"
	schedScheduled   = "scheduled"
	schedSent        = "sent"
	schedCancelled   = "cancelled"
	schedSkipped     = "skipped"
	schedFailed      = "failed"

	eventMessageIn  = "texting.message_in"
	notifyMessageIn = "message_in"
	eventMessageOut = "texting.message_out"

	pictureExpired = "Picture expired"
)

// The stop, start and help words carriers expect, matched alone in a message, any case.
var (
	stopWords  = []string{"STOP", "STOPALL", "UNSUBSCRIBE", "CANCEL", "END", "QUIT"}
	startWords = []string{"START", "UNSTOP", "YES"}
	helpWords  = []string{"HELP"}
)

// Phone labels the core's contact phones use for a mobile line.
var mobileLabels = []string{"mobile", "cell", "cell phone", "mobile phone"}

// UUID layout for stable ids: 16 bytes, version nibble at byte 6, variant at byte 8.
var (
	uuidFirst       = two * two
	uuidSecond      = uuidFirst + two
	uuidThird       = uuidFirst * two
	uuidFourth      = ten
	uuidEnd         = uuidThird * two
	uuidVersionMask = byte(uuidEnd - one)
	uuidVersion     = byte((two + two + one) * uuidEnd)
	uuidVariantMask = byte(uuidEnd*(two+two) - one)
	uuidVariant     = byte(uuidEnd * uuidThird)
)

// codeUnavailable and codeShareLinkUnavailable mark a send that failed for a temporary
// reason and sent nothing: the provider refused it as unavailable, the core asked Texting
// to slow down (429), or no share link could be made for an attachment. codeNoAnswer marks
// a send that may have reached the provider: no answer came back, or the call failed with
// a 5xx after it was sent. All three may be sent again through the same provider, which
// sends at most once per request_id; only codeNoAnswer may have been sent already.
const (
	codeUnavailable          = "unavailable"
	codeShareLinkUnavailable = "share_link_unavailable"
	codeNoAnswer             = "no_answer"
	// coreConflict is the core's own 409 code on a forwarded contract call (providerCall).
	coreConflict = "conflict"
	// codeConversationChanged refuses a send whose conversation or text changed under it.
	codeConversationChanged = "conversation_changed"
	// codeTextChanged answers a hand-over of a text that left the status its caller found
	// it in, with no provider message id (notHandedOver).
	codeTextChanged = "text_changed"
)
