package backend

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io/fs"
	"slices"
	"time"

	"teda/internal/goalbook"
	"teda/internal/goalcheck"
	"teda/internal/runmodel"
	"teda/internal/taskruntime"
	"teda/internal/uiprotocol"
	"teda/internal/verification"
)

func workspaceEvidenceVerifier(ws *TaskWorkspace, check goalcheck.RequiredCheck) (verification.EvidenceVerifier, bool) {
	if ws != nil {
		idx := slices.IndexFunc(ws.EvidenceVerifiers, func(v verification.EvidenceVerifier) bool { return v.Ref == check.VerifierRef })
		if idx >= 0 && ws.EvidenceVerifiers[idx].Authorizes(check) {
			return ws.EvidenceVerifiers[idx], true
		}
	}
	return verification.EvidenceVerifier{}, false
}

func requiredEvidencePolicy(ws *TaskWorkspace, codingVerifierRef string, confirmed []goalcheck.RequiredCheck) (string, *uiprotocol.Problem) {
	if ws == nil || (len(ws.EvidenceVerifiers) == 0 && len(ws.RequiredEvidenceByVerifier) == 0 && len(confirmed) == 0) {
		return "", nil
	}
	minimum := ws.RequiredEvidenceByVerifier[codingVerifierRef]
	if len(minimum) == 0 {
		return "", problem(uiprotocol.CodeRegistrationChanged, "当前工程的领域验收档位未声明必须通过的独立验收范围。", false)
	}
	if err := goalcheck.ValidateRequiredChecks(confirmed); err != nil {
		return "", taskInvalid("分项验收要求无效或存在重复标识。")
	}
	for _, check := range minimum {
		if !slices.Contains(confirmed, check) {
			return "", taskInvalid("请核对验收档位要求的分项「" + check.ID + "」，并使用登记的名称、范围和验收器。")
		}
	}
	digests := make(map[string]string, len(confirmed))
	for _, check := range confirmed {
		verifier, ok := workspaceEvidenceVerifier(ws, check)
		if !ok {
			return "", problem(uiprotocol.CodeRegistrationChanged, "当前工程缺少分项验收器或未登记所需核验范围。", false)
		}
		digests[check.ID] = verifier.Digest()
	}
	scope := goalcheck.CanonicalRequiredChecks(minimum)
	raw, _ := json.Marshal(struct {
		Workspace         string
		Verifier          string
		Minimum           []goalcheck.RequiredCheck
		EvidenceVerifiers map[string]string
	}{ws.Ref, codingVerifierRef, scope, digests})
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), nil
}

func (s *Service) freezeDeliveryEvidenceVerifiers(g goalbook.Goal, view taskruntime.TaskView, d *goalbook.Delivery) {
	d.EvidencePolicyDigest = view.CodingEvidencePolicyDigest
	if len(g.RequiredChecks) == 0 {
		return
	}
	ws := s.tasks.workspaceForRoot(view.SourceRoot)
	policy, prob := requiredEvidencePolicy(ws, view.VerifierRef, g.RequiredChecks)
	if prob != nil || policy != view.CodingEvidencePolicyDigest {
		return
	}
	d.EvidenceVerifierDigests = make(map[string]string, len(g.RequiredChecks))
	for _, check := range g.RequiredChecks {
		if verifier, ok := workspaceEvidenceVerifier(ws, check); ok {
			d.EvidenceVerifierDigests[check.ID] = verifier.Digest()
		}
	}
}

func (s *Service) assessDeliveryCriteria(g goalbook.Goal, d goalbook.Delivery, ws *TaskWorkspace, view taskruntime.TaskView) []goalbook.DeliveryCriterionReview {
	checks := make([]goalbook.DeliveryCriterionReview, 0, len(d.RequiredChecks))
	now := time.Now()
	for _, check := range d.RequiredChecks {
		item := goalbook.DeliveryCriterionReview{Check: check, Status: "missing", Reason: "缺少独立验收回执。"}
		verifier, ok := workspaceEvidenceVerifier(ws, check)
		if !ok || d.EvidenceVerifierDigests[check.ID] != verifier.Digest() {
			item.Reason = "冻结验收器未登记，或其登记及授权范围已变化。"
		} else if view.Candidate != nil && view.CodingSOP != nil {
			binding := goalcheck.CriterionBinding{
				WorkspaceID: s.boardWorkspaceID(), ProjectRef: ws.Ref, GoalID: g.ID, SpecRevision: g.SpecRevision,
				CriterionID: check.ID, Scope: check.Scope, VerifierRef: check.VerifierRef, VerifierDigest: verifier.Digest(), ToolVersion: verifier.ToolVersion,
				DeliveryID: d.ID, DeliveryVersion: d.Version, TaskID: d.TaskID, RunID: d.RunID,
				CandidateID: string(view.Candidate.ID), TreeDigest: view.Candidate.TreeDigest,
				PatchDigest: view.Candidate.PatchDigest, SnapshotDigest: view.CodingSOP.SnapshotDigest,
			}
			item.Binding = &binding
			receipt, digest, err := verification.ReadCriterionReceipt(verifier, binding, d.CreatedAt, now)
			switch {
			case errors.Is(err, fs.ErrNotExist):
			case err != nil:
				item.Reason = "独立回执无法通过来源、范围、候选绑定或有效期核验。"
			default:
				item.ReceiptDigest, item.ObservationRef, item.ObservationDigest = digest, receipt.ObservationRef, receipt.ObservationDigest
				item.ObservedAt, item.ExpiresAt = &receipt.ObservedAt, &receipt.ExpiresAt
				if receipt.Verdict == runmodel.VerdictVerified {
					item.Status, item.Reason = "passed", ""
				} else {
					item.Status, item.Reason = "failed", "独立验收器报告该项未通过。"
				}
			}
		}
		checks = append(checks, item)
	}
	seen := make(map[string]int, len(checks))
	for i := range checks {
		digest := checks[i].ObservationDigest
		if digest == "" {
			continue
		}
		if prev, ok := seen[digest]; ok {
			for _, index := range []int{prev, i} {
				checks[index].Status = "missing"
				checks[index].Reason = "同一份观察证据已被用于另一分项，请提交各项独立证据。"
			}
			continue
		}
		seen[digest] = i
	}
	return checks
}

func projectDeliveryCriteria(criteria []goalbook.DeliveryCriterionReview) []uiprotocol.BoardDeliveryCriterion {
	return mapSlice(criteria, func(c goalbook.DeliveryCriterionReview) uiprotocol.BoardDeliveryCriterion {
		out := uiprotocol.BoardDeliveryCriterion{
			ID: c.Check.ID, Label: c.Check.Label, Scope: c.Check.Scope, VerifierRef: c.Check.VerifierRef,
			Status: c.Status, Reason: c.Reason, ReceiptBinding: (*uiprotocol.BoardCriterionBinding)(c.Binding),
		}
		if c.Binding != nil && c.ReceiptDigest != "" {
			out.Evidence = &uiprotocol.BoardDeliveryReviewEvidence{
				ReceiptRef: c.ObservationRef, ReceiptDigest: c.ReceiptDigest, ObservationDigest: c.ObservationDigest, RunID: c.Binding.RunID,
				ToolVersion: c.Binding.ToolVersion, ObservedAt: c.ObservedAt, ExpiresAt: c.ExpiresAt,
				CandidateID: c.Binding.CandidateID, PatchDigest: c.Binding.PatchDigest,
				SnapshotDigest: c.Binding.SnapshotDigest, VerifierDigest: c.Binding.VerifierDigest, Verdict: c.Status,
			}
		}
		return out
	})
}

func deliveryCriteriaProblem(criteria []goalbook.DeliveryCriterionReview) *uiprotocol.Problem {
	if slices.ContainsFunc(criteria, func(c goalbook.DeliveryCriterionReview) bool { return c.Status != "passed" }) {
		return problem(uiprotocol.CodeEvidenceUnavailable, "原目标仍有缺少独立证据或验收失败的分项。", false)
	}
	return nil
}
