package api

// Additions made while building the server. They extend the contract without changing it.

// HeaderAccepted carries LogReply.Accepted on a 409 conflict from machine.log (offset beyond what
// the server holds), so the agent can resend from that offset. An empty heartbeat at offset 0 also
// returns the accepted count.
const HeaderAccepted = "X-Pitlane-Accepted"

// EvMachineInvited is emitted when machines.invite creates a join code (never the code itself).
const EvMachineInvited = "machine.invited"

// InviteResult is what machines.invite returns: the invite plus the server URL a machine should
// join (serve.yaml public_url, or the URL the request came in on).
type InviteResult struct {
	Invite
	Server string `json:"server"`
}

// EventTypes lists every event type, for `pitlane schema`.
var EventTypes = []string{
	EvJobQueued, EvJobStarted, EvJobRequeued, EvJobFinished, EvJobCancelRequested, EvJobPrioritized,
	EvMachineJoined, EvMachineInvited, EvMachineState, EvMachineRemoved,
	EvProjectApplied, EvSettingsChanged, EvTokenCreated, EvTokenRevoked,
}

// ErrorCodes lists every stable error code, for `pitlane schema`.
var ErrorCodes = []string{
	CodeBadRequest, CodeUnauthorized, CodeForbidden, CodeNotFound, CodeUnknownProject, CodeUnknownScope,
	CodeCommandRefused, CodeCommitMissing, CodeNoIdleMachine, CodeNoCapacity, CodeStaleLease,
	CodeNotQueued, CodeNotWithdrawable, CodeInvalidSpec, CodeInviteInvalid, CodeConflict, CodeInternal,
}
