package api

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
