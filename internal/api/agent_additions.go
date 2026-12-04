package api

// LogConflict is the body of a 409 answer to machine.log whose offset does not match the bytes the
// server holds for the attempt (code "conflict"): the Error fields plus Accepted, the offset the
// agent must resend from. On the wire it is an Error object with one extra field, "accepted", so
// clients that only know Error still decode it.
type LogConflict struct {
	Code     string `json:"code"`
	Message  string `json:"message"`
	Next     string `json:"next,omitempty"`
	Accepted int64  `json:"accepted"`
}

func (e *LogConflict) Error() string {
	return (&Error{Code: e.Code, Message: e.Message, Next: e.Next}).Error()
}

// APIError returns the conflict as a plain *Error (status 409).
func (e *LogConflict) APIError() *Error {
	return &Error{Code: e.Code, Message: e.Message, Next: e.Next, Status: 409}
}
