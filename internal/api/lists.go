package api

// Lists of every event type and error code, so `pitlane schema` and the MCP server can print them
// without a server. lists_test.go fails if a new Ev*/Code* constant is not listed here.

// EventTypes lists every event type, in declaration order.
var EventTypes = []string{
	EvJobQueued, EvJobStarted, EvJobRequeued, EvJobFinished, EvJobCancelRequested, EvJobPrioritized,
	EvMachineJoined, EvMachineInvited, EvMachineState, EvMachineRemoved, EvProjectApplied, EvSettingsChanged, EvSavingsChanged,
	EvTokenCreated, EvTokenRevoked, EvJobPreempted, EvMachineRequested, EvMachineApproved, EvMachineRejected,
	EvJobPhase, EvWorkUpdated, EvImageBuilt, EvImageLoaded, EvImageDeleted,
	EvApprovalRequested, EvApprovalWithdrawn, EvApprovalDecided, EvAttachmentAdded, EvAttachmentDeleted, EvMachineBudget,
	EvIssueCreated, EvIssueUpdated, EvIssueCommented, EvIssueLinked, EvIssueReady, EvMachineTailnetKey, EvMachineDiskLow, EvMachineDiskOK,
	EvMachineUnhealthy, EvMachineHealthy, EvMachineQuarantined, EvMachineUnquarantined,
	EvCloudConfigChanged, EvCloudWorkerStarted, EvCloudWorkerJoined, EvCloudWorkerRemoved, EvCloudBaked, EvCloudWarmDropped,
	EvDevicePaired, EvDeviceRevoked,
}

// ErrorCodes lists every stable error code.
var ErrorCodes = []string{
	CodeBadRequest, CodeUnauthorized, CodeForbidden, CodeNotFound, CodeUnknownProject, CodeUnknownScope,
	CodeCommandRefused, CodeCommitMissing, CodeNoIdleMachine, CodeNoCapacity, CodeStaleLease, CodeNotQueued,
	CodeNotWithdrawable, CodeInvalidSpec, CodeInviteInvalid, CodeConflict, CodeBusy, CodeInternal,
	CodeJoinRequestsOff, CodeJoinRejected, CodeJoinExpired, CodeSuperseded, CodeImageBuilding, CodeTooLarge, CodeBuildRefused, CodeBaseMismatch,
	CodeUnsupportedType, CodePersonRequired, CodeNoScreenWorker, CodeScreensWarming, CodeScreensTimeout,
}

// StatusOf returns the HTTP status for an error code (500 for unknown codes).
func StatusOf(code string) int {
	if st, ok := statusOf[code]; ok {
		return st
	}
	return 500
}
