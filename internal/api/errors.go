package api

import (
	"errors"
	"fmt"
	"net/http"
)

// Error is every non-2xx response body: a stable code an agent can branch on, a message for people,
// and a next step (usually an operation name or a command).
type Error struct {
	Code    string `json:"code"`
	Message string `json:"message"`
	Next    string `json:"next,omitempty"`
	Status  int    `json:"-"`
}

func (e *Error) Error() string {
	if e.Next != "" {
		return fmt.Sprintf("%s: %s (next: %s)", e.Code, e.Message, e.Next)
	}
	return e.Code + ": " + e.Message
}

// Stable error codes. Never rename one; add new ones.
const (
	CodeBadRequest      = "bad_request"
	CodeUnauthorized    = "unauthorized"
	CodeForbidden       = "forbidden" // token lacks the scope
	CodeNotFound        = "not_found"
	CodeUnknownProject  = "unknown_project"
	CodeUnknownScope    = "unknown_scope"
	CodeCommandRefused  = "command_not_allowed" // custom command on a scope without allow_command
	CodeCommitMissing   = "commit_missing"      // upload it first: git.negotiate + git.upload
	CodeNoIdleMachine   = "no_idle_machine"     // if_idle and no matching machine waits
	CodeNoCapacity      = "no_capacity"         // no machine online could ever fit the job (cost/labels)
	CodeStaleLease      = "stale_lease"         // the lease moved on; stop the job
	CodeNotQueued       = "not_queued"          // withdraw/prioritize on a job no longer queued
	CodeNotWithdrawable = "not_withdrawable"    // only handoff jobs can be withdrawn
	CodeInvalidSpec     = "invalid_spec"
	CodeInviteInvalid   = "invite_invalid"
	CodeConflict        = "conflict"
	CodeBusy            = "busy"             // the server is at its limit for this kind of work; retry shortly
	CodeImageBuilding   = "image_building"   // another machine builds this image; wait for it (GET with wait_ms)
	CodeTooLarge        = "too_large"        // the upload is over its size limit
	CodeBuildRefused    = "build_refused"    // this machine may not build the image (its base, build_labels); it loads it once built
	CodeBaseMismatch    = "base_mismatch"    // the machine's release is not the one whose base the image key names: no build there, no point waiting
	CodeUnsupportedType = "unsupported_type" // an attachment that is not png, jpeg, webp, gif, mp4 or webm
	CodePersonRequired  = "person_required"  // a people operation (approvals.decide) from a bearer token, or from a token-login session where Access is configured
	// Approve-on-join.
	CodeJoinRequestsOff = "join_requests_disabled" // settings join_requests is off: use an invite
	CodeJoinRejected    = "join_rejected"          // an admin rejected the join request
	CodeJoinExpired     = "join_expired"           // the join request expired or was replaced
	CodeSuperseded      = "superseded"             // a newer long poll of the same join request took over
	// Screens.
	CodeNoScreenWorker = "no_screen_worker" // no machine with screens_slots is online
	CodeScreensWarming = "screens_warming"  // no slot of the project is warm yet; one is being warmed
	CodeScreensTimeout = "screens_timeout"  // the screens machine did not answer in time
	CodeInternal       = "internal"
)

var statusOf = map[string]int{
	CodeBadRequest: 400, CodeInvalidSpec: 400, CodeCommandRefused: 400, CodeUnknownScope: 400,
	CodeUnauthorized: 401, CodeInviteInvalid: 401,
	CodeForbidden: 403, CodePersonRequired: 403, CodeJoinRequestsOff: 403, CodeJoinRejected: 403, CodeBuildRefused: 403,
	CodeNotFound: 404, CodeUnknownProject: 404,
	CodeStaleLease: 409, CodeNotQueued: 409, CodeNotWithdrawable: 409, CodeConflict: 409, CodeNoIdleMachine: 409, CodeSuperseded: 409,
	CodeImageBuilding: 409, CodeBaseMismatch: 409,
	CodeJoinExpired:   410,
	CodeCommitMissing: 412, CodeTooLarge: 413, CodeUnsupportedType: 415, CodeNoCapacity: 422, CodeBusy: 429,
	CodeInternal:       500,
	CodeNoScreenWorker: 503, CodeScreensWarming: 503, CodeScreensTimeout: 504,
}

// E builds an Error with the HTTP status for its code.
func E(code, next, format string, a ...any) *Error {
	st, ok := statusOf[code]
	if !ok {
		st = http.StatusInternalServerError
	}
	return &Error{Code: code, Message: fmt.Sprintf(format, a...), Next: next, Status: st}
}

// AsError returns err as an *Error (wrapping unknown errors as internal).
func AsError(err error) *Error {
	var e *Error
	if errors.As(err, &e) {
		return e
	}
	return E(CodeInternal, "", "%v", err)
}

// IsCode reports whether err is an *Error with the given code.
func IsCode(err error, code string) bool {
	var e *Error
	return errors.As(err, &e) && e.Code == code
}
