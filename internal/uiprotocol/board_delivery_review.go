package uiprotocol

import "time"

type BoardRequiredCheck struct {
	ID          string `json:"id" yaml:"id"`
	Label       string `json:"label" yaml:"label"`
	Scope       string `json:"scope" yaml:"scope"`
	VerifierRef string `json:"verifier_ref" yaml:"verifier_ref"`
}

type BoardCriterionBinding struct {
	ToolVersion     string `json:"tool_version"`
	WorkspaceID     string `json:"workspace_id"`
	ProjectRef      string `json:"project_ref"`
	GoalID          string `json:"goal_id"`
	SpecRevision    uint64 `json:"spec_revision"`
	CriterionID     string `json:"criterion_id"`
	Scope           string `json:"scope"`
	VerifierRef     string `json:"verifier_ref"`
	VerifierDigest  string `json:"verifier_digest"`
	TaskID          string `json:"task_id"`
	RunID           string `json:"run_id"`
	DeliveryID      string `json:"delivery_id"`
	DeliveryVersion int    `json:"delivery_version"`
	CandidateID     string `json:"candidate_id"`
	TreeDigest      string `json:"tree_digest"`
	PatchDigest     string `json:"patch_digest"`
	SnapshotDigest  string `json:"snapshot_digest"`
}

type BoardRequiredCheckRevision struct {
	Title        string               `json:"title,omitempty"`
	Objective    string               `json:"objective,omitempty"`
	Constraints  []string             `json:"constraints,omitempty"`
	Acceptance   []string             `json:"acceptance,omitempty"`
	SpecRevision uint64               `json:"spec_revision"`
	Checks       []BoardRequiredCheck `json:"checks"`
}

type BoardDeliveryCriterion struct {
	ReceiptBinding *BoardCriterionBinding       `json:"receipt_binding,omitempty"`
	ID             string                       `json:"id"`
	Label          string                       `json:"label"`
	Scope          string                       `json:"scope"`
	VerifierRef    string                       `json:"verifier_ref"`
	Status         string                       `json:"status"`
	Reason         string                       `json:"reason,omitempty"`
	Evidence       *BoardDeliveryReviewEvidence `json:"evidence,omitempty"`
}

// BoardDeliveryReviewHeader opts native callers in to delivery review fields in the current UI revision.
const BoardDeliveryReviewHeader = "Teda-Board-Delivery-Review"

const (
	BoardDeliveryReviewPending  = "pending"
	BoardDeliveryReviewBlocked  = "blocked"
	BoardDeliveryReviewAccepted = "accepted"
	BoardDeliveryReviewReturned = "returned"
)

// BoardDeliveryReview connects the current goal to its versioned evidence and user decision.
type BoardDeliveryReview struct {
	Criteria        []BoardDeliveryCriterion     `json:"criteria,omitempty"`
	Status          string                       `json:"status"`
	ReviewDigest    string                       `json:"review_digest,omitempty"`
	Reason          string                       `json:"reason,omitempty"`
	CheckedCriteria []int                        `json:"checked_criteria,omitempty"`
	Acceptance      []string                     `json:"acceptance,omitempty"`
	ReviewedAt      *time.Time                   `json:"reviewed_at,omitempty"`
	CanAccept       bool                         `json:"can_accept"`
	CanReturn       bool                         `json:"can_return"`
	Evidence        *BoardDeliveryReviewEvidence `json:"evidence,omitempty"`
	Limitations     []string                     `json:"limitations,omitempty"`
}

// BoardDeliveryReviewEvidence identifies the independent report for the exact frozen candidate.
type BoardDeliveryReviewEvidence struct {
	ToolVersion       string     `json:"tool_version,omitempty"`
	ObservedAt        *time.Time `json:"observed_at,omitempty"`
	ExpiresAt         *time.Time `json:"expires_at,omitempty"`
	ObservationDigest string     `json:"observation_digest,omitempty"`
	ReceiptRef        string     `json:"receipt_ref,omitempty"`
	ReceiptDigest     string     `json:"receipt_digest,omitempty"`
	RunID             string     `json:"run_id,omitempty"`
	CandidateID       string     `json:"candidate_id,omitempty"`
	PatchDigest       string     `json:"patch_digest,omitempty"`
	SnapshotDigest    string     `json:"snapshot_digest,omitempty"`
	ReportRef         string     `json:"report_ref,omitempty"`
	ReportDigest      string     `json:"report_digest,omitempty"`
	VerifierDigest    string     `json:"verifier_digest,omitempty"`
	Verdict           string     `json:"verdict,omitempty"`
}
