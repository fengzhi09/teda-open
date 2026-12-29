package uiprotocol

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestInteractionDeliveryProtocolRoundTripAndEnums(t *testing.T) {
	if !IsInteractionDeliveryMode(InteractionDeliveryModeCodingPreview) {
		t.Fatalf("coding_preview 应为受支持交付核验模式")
	}
	if !IsInteractionDeliveryMode(InteractionDeliveryModePresalesPractice) {
		t.Fatalf("presales_practice 应为受支持交付核验模式")
	}
	if IsInteractionDeliveryMode("arbitrary_mode") {
		t.Fatalf("未知模式不应通过校验")
	}

	now := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)
	binding := &InteractionDeliveryBinding{
		Mode:            InteractionDeliveryModeCodingPreview,
		DeliveryID:      "dlv-code-9",
		DeliveryVersion: 2,
		DeliveryKind:    "coding_patch",
		SuiteID:         SuiteCodingID,
		GoalID:          "goal-1",
		WorkspaceID:     "ws-1",
		TaskID:          "task-1",
		SourceRunID:     "run-1",
		CandidateID:     "cand-1",
		ApplyID:         "apply-1",
		ContentDigest:   strings.Repeat("a", 64),
		PatchDigest:     strings.Repeat("b", 64),
		VerifierDigest:  strings.Repeat("c", 64),
		PreviewDigest:   strings.Repeat("d", 64),
		PreviewPath:     "product-card.html",
		PreviewURL:      "http://127.0.0.1:18080/preview/tok/product-card.html",
	}

	out := InteractionGetOut{
		GoalID:       "goal-1",
		GoalRevision: 4,
		Grants: []InteractionGrant{{
			GrantID: "g-1",
			AllowedTargets: []InteractionTargetScopeRule{{
				Kind:           InteractionTargetWindow,
				AppID:          "practice-chat",
				WindowID:       "0x123",
				PracticeWindow: true,
			}},
		}},
		Proposals: []InteractionProposal{{
			ProposalID: "prp-1",
			Delivery:   binding,
		}},
		Receipts: []InteractionReceipt{{
			ReceiptID: "rcp-1",
			Delivery:  binding,
		}},
		DeliveryVerifications: []InteractionDeliveryVerification{{
			DeliveryID:            "dlv-code-9",
			DeliveryVersion:       2,
			DeliveryKind:          "coding_patch",
			DeliveryStatus:        "ready",
			IsLatest:              true,
			Mode:                  InteractionDeliveryModeCodingPreview,
			VerificationStatus:    InteractionDeliveryVerifyMismatch,
			EffectStatus:          "verification_mismatch",
			Mismatch:              true,
			MismatchReason:        "页面价格展示与预期断言不符",
			LatestProposalID:      "prp-1",
			LatestReceiptID:       "rcp-1",
			EvidenceIDs:           []string{"evd-1"},
			CheckedAt:             &now,
			PreservesSuiteHistory: true,
			SuiteCallCountDelta:   0,
		}},
	}

	raw, err := json.Marshal(out)
	if err != nil {
		t.Fatalf("Marshal InteractionGetOut: %v", err)
	}
	var decoded InteractionGetOut
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("Unmarshal InteractionGetOut: %v", err)
	}
	if len(decoded.Grants) != 1 || !decoded.Grants[0].AllowedTargets[0].PracticeWindow {
		t.Fatalf("PracticeWindow 往返丢失: %+v", decoded.Grants)
	}
	if decoded.Proposals[0].Delivery == nil || decoded.Proposals[0].Delivery.PatchDigest != binding.PatchDigest {
		t.Fatalf("Proposal.Delivery 往返丢失: %+v", decoded.Proposals[0].Delivery)
	}
	if decoded.Receipts[0].Delivery == nil || decoded.Receipts[0].Delivery.PreviewDigest != binding.PreviewDigest {
		t.Fatalf("Receipt.Delivery 往返丢失: %+v", decoded.Receipts[0].Delivery)
	}
	if len(decoded.DeliveryVerifications) != 1 || !decoded.DeliveryVerifications[0].Mismatch || !decoded.DeliveryVerifications[0].PreservesSuiteHistory || decoded.DeliveryVerifications[0].SuiteCallCountDelta != 0 {
		t.Fatalf("DeliveryVerifications 往返异常: %+v", decoded.DeliveryVerifications)
	}

	grantArgs := InteractionGrantArgs{
		InteractionCommandMeta: InteractionCommandMeta{CommandID: "cmd-g1", GoalID: "g-1"},
		ExpectedGoalRevision:   3,
		DriverID:               "bu.playwright",
		Scopes:                 []string{InteractionScopeObserve, InteractionScopeInteract},
		TTLSeconds:             300,
		DeliveryVerify: &InteractionDeliveryVerifyRequest{
			Mode:            InteractionDeliveryModeCodingPreview,
			DeliveryID:      "dlv-1",
			DeliveryVersion: 2,
			PreviewPath:     "product-card.html",
		},
	}
	rawGrant, err := json.Marshal(grantArgs)
	if err != nil {
		t.Fatalf("Marshal InteractionGrantArgs: %v", err)
	}
	var decodedGrant InteractionGrantArgs
	if err := json.Unmarshal(rawGrant, &decodedGrant); err != nil {
		t.Fatalf("Unmarshal InteractionGrantArgs: %v", err)
	}
	if decodedGrant.DeliveryVerify == nil || decodedGrant.DeliveryVerify.Mode != InteractionDeliveryModeCodingPreview ||
		decodedGrant.DeliveryVerify.DeliveryID != "dlv-1" || decodedGrant.DeliveryVerify.DeliveryVersion != 2 ||
		decodedGrant.DeliveryVerify.PreviewPath != "product-card.html" {
		t.Fatalf("InteractionGrantArgs.DeliveryVerify 往返丢失: %+v", decodedGrant.DeliveryVerify)
	}
}
