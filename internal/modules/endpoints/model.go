// Package endpoints reaches a bot over HTTP, so that it need not hold a gateway connection
// (issue #74): one https address per bot that gets its interactions, answered in the response,
// and the few events its developer picks, tried again when they are not accepted. Every request
// is signed with a key of the bot's own. The owner sees how the last ones went (Delivery).
package endpoints

import (
	"net/http"
	"slices"
	"time"
)

// Endpoint is where a bot is reached.
type Endpoint struct {
	BotID         int64
	ApplicationID int64
	URL           string
	Events        []string
	// FailingSince is when events began to be refused, nil while they are not.
	FailingSince *time.Time
	UpdatedAt    time.Time
}

// The events an endpoint can ask for, named as on the gateway. Not everything a connection
// hears: a room's messages would be a request for every line anyone writes, so a message comes
// only when it is to the bot.
const (
	EventAdded        = "SPACE_CREATE" // the bot was added to a space
	EventRemoved      = "SPACE_LEAVE"  // the bot is no longer in one
	EventMemberJoined = "SPACE_MEMBER_ADD"
	EventMemberLeft   = "SPACE_MEMBER_REMOVE"
	EventMessage      = "MESSAGE_CREATE" // a PM to the bot, or a message that mentions it
)

// Events is every event there is to choose from.
var Events = []string{EventAdded, EventRemoved, EventMemberJoined, EventMemberLeft, EventMessage}

func (e *Endpoint) wants(event string) bool { return slices.Contains(e.Events, event) }

// stopAfter is how long an endpoint may refuse every event before no more are sent to it.
const stopAfter = 72 * time.Hour

// Stopped reports whether events are no longer sent, until the owner saves the endpoint again.
func (e *Endpoint) Stopped(now time.Time) bool {
	return e.FailingSince != nil && now.Sub(*e.FailingSince) > stopAfter
}

// Kinds of delivery.
const (
	KindPing         = "ping"
	KindCommand      = "command"
	KindPress        = "press"
	KindForm         = "form"
	KindAutocomplete = "autocomplete"
	KindEvent        = "event"
)

// Why a delivery failed.
const (
	FailedBlocked   = "blocked_address" // it leads into a private network
	FailedConnect   = "unreachable"
	FailedTLS       = "bad_certificate"
	FailedTimeout   = "timeout"
	FailedRedirect  = "redirect" // never followed
	FailedStatus    = "status"
	FailedSize      = "answer_too_large"
	FailedAnswer    = "bad_answer" // what came back is not an answer, or was refused
	FailedBusy      = "busy"       // too many are waiting for it already
	FailedSignature = "ignores_signature"
)

// Delivery is one request made to an endpoint, as its owner is shown it. It names no person,
// space or room.
type Delivery struct {
	ID int64
	// DeliveryID is the id the bot got: the interaction's, or the event's.
	DeliveryID int64
	Kind       string
	Name       string // the command or event
	Attempt    int
	Status     int // 0 when nothing came back
	Error      string
	Detail     string // what was wrong with the bot's answer
	Took       time.Duration
	At         time.Time
	RetryAt    *time.Time
}

// Error is a refusal of what an owner asked for.
type Error struct {
	Status  int
	Code    string
	Message string
}

func (e *Error) Error() string { return e.Message }

var (
	ErrURL    = &Error{http.StatusBadRequest, "invalid_endpoint_url", "the address must be an https url of at most 500 characters, without a user name or a #"}
	ErrEvents = &Error{http.StatusBadRequest, "invalid_endpoint_events", "unknown event"}
)

// refused is why an address was not taken: what a delivery to it failed with.
func refused(reason, detail string) *Error {
	msg := map[string]string{
		FailedBlocked:   "the address leads into a private network",
		FailedConnect:   "the address could not be reached",
		FailedTLS:       "the address has no valid certificate",
		FailedTimeout:   "the address did not answer in time",
		FailedRedirect:  "the address redirects somewhere else",
		FailedStatus:    "the address did not accept the test request",
		FailedSize:      "the address did not answer the test request with {\"type\": 1}",
		FailedAnswer:    "the address did not answer the test request with {\"type\": 1}",
		FailedSignature: "the address accepted a request with a wrong signature: it must answer 401 to one",
	}[reason]
	if detail != "" {
		msg += " (" + detail + ")"
	}
	return &Error{http.StatusUnprocessableEntity, "endpoint_" + reason, msg}
}
