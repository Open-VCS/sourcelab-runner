package pipeline

// DAGApprovalProtocol preserves a gated graph's protocol on every lease,
// including its preparatory jobs that don't require individual approval.
const DAGApprovalProtocol = "dag-approval-v1"

const (
	DAGApprovalHeader      = "SourceLab-Pipeline-Approvals"
	DAGApprovalHeaderValue = "1"
)
