package suitebilling

import (
	"context"
	"database/sql"
	"errors"
)

const callAdjustmentKind = "call_adjusted"

// AdjustmentPlan binds a dispute correction to the original receipt and ledger version.
type AdjustmentPlan struct {
	Workspace        string `json:"workspace"`
	InvocationID     string `json:"invocation_id"`
	ReceiptID        string `json:"receipt_id"`
	CommandID        string `json:"command_id"`
	PriceRevision    string `json:"price_revision"`
	Currency         string `json:"currency"`
	ExpectedRevision uint64 `json:"expected_revision"`
	DeltaMinor       int64  `json:"delta_minor"`
	Evidence         string `json:"evidence"`
	Reason           string `json:"reason"`
}

type Adjustment struct {
	AdjustmentPlan
	AuthorizedBy string `json:"authorized_by"`
	Revision     uint64 `json:"revision"`
	BeforeMinor  int64  `json:"before_minor"`
	AfterMinor   int64  `json:"after_minor"`
}

type CallDetail struct {
	Original      Receipt     `json:"original"`
	OriginalMinor int64       `json:"original_minor"`
	NetMinor      int64       `json:"net_minor"`
	Revision      uint64      `json:"revision"`
	Lines         []Line      `json:"lines"`
	Basis         []CallBasis `json:"-"`
}

// CallDetail reads the original receipt and ledger entries from one snapshot.
func (s *Store) CallDetail(ctx context.Context, workspace, invocationID string) (out CallDetail, err error) {
	if !validText(workspace, invocationID) {
		return CallDetail{}, ErrInvalid
	}
	err = s.transaction(ctx, func(tx *sql.Tx) error {
		out, err = readCallDetail(ctx, tx, workspace, invocationID)
		if err != nil {
			return err
		}
		out.Basis, err = readCallBasis(ctx, tx, workspace, invocationID, out)
		return err
	})
	return out, err
}

func readCallDetail(ctx context.Context, tx *sql.Tx, workspace, invocationID string) (CallDetail, error) {
	original, err := getReceipt(ctx, tx, workspace, invocationID)
	if err != nil {
		return CallDetail{}, err
	}
	lines, err := readPayloads[Line](ctx, tx, `SELECT payload FROM suite_billing_history
		WHERE workspace = ? AND publisher = ? AND suite = ? AND subject = ?
		AND kind IN ('reserved', 'unknown', 'succeeded', 'failed', 'canceled', 'call_adjusted') ORDER BY id`,
		workspace, original.Request.Target.PublisherID, original.Request.Target.SuiteID, invocationID)
	if err != nil {
		return CallDetail{}, err
	}
	return verifyCallLines(original, lines)
}

func verifyCallLines(original Receipt, lines []Line) (CallDetail, error) {
	out := CallDetail{Original: original, Lines: lines}
	var status Status
	var evidence string
	for _, line := range lines {
		if line.Suite != original.Request.Target.SuiteKey || line.Subject != original.Request.InvocationID ||
			line.PriceRevision != original.Price.Revision || line.Currency != original.Price.Currency ||
			(line.Kind != callAdjustmentKind && line.Adjustment != nil) {
			return CallDetail{}, ErrConflict
		}
		switch line.Kind {
		case string(Reserved):
			if status != "" || line.Reference != original.ID || line.Minor != 0 {
				return CallDetail{}, ErrConflict
			}
			status = Reserved
		case string(Unknown), string(Succeeded), string(Failed), string(Canceled):
			next := Status(line.Kind)
			if !canRecordOutcome(status, next) || !validText(line.Reference) {
				return CallDetail{}, ErrConflict
			}
			var minor int64
			if next == Succeeded {
				minor = original.Price.CallMinor
				out.OriginalMinor, out.NetMinor = minor, minor
			}
			if line.Minor != minor || minor < 0 {
				return CallDetail{}, ErrConflict
			}
			status, evidence = next, line.Reference
		case callAdjustmentKind:
			a := line.Adjustment
			if status != Succeeded || a == nil || !validText(a.AuthorizedBy, a.Evidence, a.Reason) || a.Workspace != original.Request.Workspace ||
				a.InvocationID != original.Request.InvocationID || a.ReceiptID != original.ID ||
				a.CommandID != line.Reference || a.PriceRevision != original.Price.Revision ||
				a.Currency != original.Price.Currency || line.PriceRevision != a.PriceRevision || line.Currency != a.Currency ||
				a.ExpectedRevision != out.Revision || a.Revision != out.Revision+1 || a.BeforeMinor != out.NetMinor ||
				a.DeltaMinor != line.Minor || line.Minor == 0 ||
				line.Minor < -out.NetMinor || line.Minor > out.OriginalMinor-out.NetMinor ||
				a.AfterMinor != out.NetMinor+line.Minor {
				return CallDetail{}, ErrConflict
			}
			out.NetMinor += line.Minor
			out.Revision = a.Revision
		default:
			return CallDetail{}, ErrConflict
		}
	}
	if status == "" || status != original.Status || evidence != original.Evidence {
		return CallDetail{}, ErrConflict
	}
	return out, nil
}

// PreviewAdjustment validates the proposed correction with the same rules as a commit.
func (s *Store) PreviewAdjustment(ctx context.Context, plan AdjustmentPlan, operator string) (Adjustment, error) {
	return s.adjust(ctx, plan, operator, false)
}

// ApplyAdjustment appends a correction once. The original receipt and successful-call count stay intact.
func (s *Store) ApplyAdjustment(ctx context.Context, plan AdjustmentPlan, operator string) (Adjustment, error) {
	return s.adjust(ctx, plan, operator, true)
}

func (s *Store) adjust(ctx context.Context, plan AdjustmentPlan, operator string, apply bool) (out Adjustment, err error) {
	if !validText(plan.Workspace, plan.InvocationID, plan.ReceiptID, plan.CommandID, plan.PriceRevision,
		plan.Evidence, plan.Reason, operator) || !validCurrency(plan.Currency) || plan.DeltaMinor == 0 {
		return Adjustment{}, ErrInvalid
	}
	err = s.transaction(ctx, func(tx *sql.Tx) error {
		detail, err := readCallDetail(ctx, tx, plan.Workspace, plan.InvocationID)
		if err != nil {
			return err
		}
		var existing Line
		err = readPayload(tx.QueryRowContext(ctx, `SELECT payload FROM suite_billing_history
			WHERE workspace = ? AND kind = 'call_adjusted' AND reference = ?`, plan.Workspace, plan.CommandID), &existing)
		if err == nil {
			if existing.Adjustment == nil || existing.Adjustment.AdjustmentPlan != plan || existing.Adjustment.AuthorizedBy != operator {
				return ErrConflict
			}
			out = *existing.Adjustment
			return nil
		}
		if !errors.Is(err, ErrNotFound) {
			return err
		}
		original := detail.Original
		if original.ID != plan.ReceiptID || original.Price.Revision != plan.PriceRevision || original.Price.Currency != plan.Currency ||
			detail.Revision != plan.ExpectedRevision || original.Status != Succeeded {
			return ErrConflict
		}
		if plan.DeltaMinor < -detail.NetMinor || plan.DeltaMinor > detail.OriginalMinor-detail.NetMinor {
			return ErrInvalid
		}
		var evidenceUsed bool
		err = tx.QueryRowContext(ctx, `SELECT EXISTS(
			SELECT 1 FROM suite_billing_history WHERE workspace = ? AND kind = 'call_adjusted'
				AND json_extract(payload, '$.adjustment.evidence') = ?
			UNION ALL
			SELECT 1 FROM suite_billing_history WHERE workspace = ? AND reference = ?
				AND kind IN ('succeeded', 'unknown', 'failed', 'canceled')
			UNION ALL
			SELECT 1 FROM suite_billing_history WHERE workspace = ? AND reference = ? AND subject = ? AND kind = 'reserved'
			UNION ALL
			SELECT 1 FROM suite_billing_history WHERE workspace = ? AND reference = ? AND subject = ? AND kind = 'call_adjusted'
		)`, plan.Workspace, plan.Evidence, plan.Workspace, plan.Evidence, plan.Workspace, plan.Evidence, plan.InvocationID, plan.Workspace, plan.Evidence, plan.InvocationID).Scan(&evidenceUsed)
		if err != nil {
			return err
		}
		if evidenceUsed {
			return ErrConflict
		}
		out = Adjustment{
			AdjustmentPlan: plan, AuthorizedBy: operator, Revision: detail.Revision + 1,
			BeforeMinor: detail.NetMinor, AfterMinor: detail.NetMinor + plan.DeltaMinor,
		}
		if !apply {
			return nil
		}
		return appendLine(ctx, tx, plan.Workspace, Line{
			Kind: callAdjustmentKind, Suite: original.Request.Target.SuiteKey, Subject: plan.InvocationID,
			Reference: plan.CommandID, PriceRevision: plan.PriceRevision, Currency: plan.Currency,
			Minor: plan.DeltaMinor, Adjustment: &out,
		})
	})
	if err != nil {
		return Adjustment{}, err
	}
	return out, nil
}
