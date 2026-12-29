package backend

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"teda/internal/builtins"
	"teda/internal/goalbook"
	"teda/internal/resource"
	"teda/internal/suitebilling"
	"teda/internal/suiterun"
	"teda/internal/taskruntime"
	"teda/internal/uiprotocol"
)

var codingBillableEntry = resource.SuiteVersionRef{
	SuiteKey: resource.SuiteKey{PublisherID: builtins.PublisherBuiltinID, SuiteID: "coding"}, Revision: builtins.SuiteCodingRevision, Entry: builtins.CodingCapability,
}

var presalesBillableEntry = resource.SuiteVersionRef{
	SuiteKey: resource.SuiteKey{PublisherID: builtins.PublisherBuiltinID, SuiteID: "customer-service"}, Revision: builtins.SuiteCustomerServiceRev, Entry: builtins.CustomerServiceCapability,
}

func suiteBillingProblem(err error) *uiprotocol.Problem {
	switch {
	case errors.Is(err, suitebilling.ErrDenied):
		return problem(uiprotocol.CodeAccessDenied, "套件权益未开通、已到期或已撤销。", false)
	case errors.Is(err, suitebilling.ErrQuota):
		var used *suitebilling.QuotaError
		if errors.As(err, &used) {
			return problem(uiprotocol.CodeBudgetExceeded, fmt.Sprintf(
				"本次持有额度为 %d 次，成功 %d 次，已预留 %d 次，待核对 %d 次。",
				used.Limit, used.Successful, used.Reserved, used.Unknown), false)
		}
		return problem(uiprotocol.CodeBudgetExceeded, "套件调用额度不足。", false)
	case errors.Is(err, suitebilling.ErrInvalid):
		return problem(uiprotocol.CodeInvalidArgument, "套件调用信息未通过校验。", false)
	case errors.Is(err, suitebilling.ErrConflict):
		return problem(uiprotocol.CodeConflict, "套件调用已受理或确认信息有变化，请查原调用回执。", false)
	default:
		return problem(uiprotocol.CodeDependencyUnavailable, "无法读取或更新套件核算记录。", true)
	}
}

func (s *Service) boardSuiteUsage(ctx context.Context, goals []goalbook.Goal) (suiterun.Usage, string, error) {
	if s.cfg.SuiteBilling == nil {
		out := suiterun.ComputeUsage(goals, func(id, rev string) bool {
			_, ok := lookupBuiltinSuite(id, rev)
			return ok
		})
		return out, "local_estimate", nil
	}
	preview, err := s.cfg.SuiteBilling.Preview(ctx, s.boardWorkspaceID())
	return suiterun.Usage{HeldSuites: preview.HeldSuites, SuccessfulCalls: preview.Successful}, "ledger_preview", err
}

func (s *Service) admitSuiteCall(ctx context.Context, request suitebilling.Request) (suitebilling.Receipt, bool, error) {
	ledger := s.cfg.SuiteBilling
	request.Workspace = s.boardWorkspaceID()
	if request.Selection.Pin.InstallationID != "" {
		request.Target = request.Selection.Pin.Version
	}
	orig, err := ledger.Lookup(ctx, request.Workspace, request.InvocationID)
	if err != nil && !errors.Is(err, suitebilling.ErrNotFound) {
		return suitebilling.Receipt{}, false, err
	}
	if err == nil {
		request.PriceRevision = orig.Request.PriceRevision
		if request.Selection.Pin.InstallationID == "" && legacyBillingEntry(orig.Request.Target, request.Target) {
			request.Target = orig.Request.Target
		}
	} else {
		holding, err := ledger.Terms(ctx, request.Workspace, request.Target.SuiteKey)
		if err != nil {
			return suitebilling.Receipt{}, false, err
		}
		request.PriceRevision = holding.Price.Revision
	}
	return ledger.Admit(ctx, request)
}

func (s *Service) admitCodingCall(ctx context.Context, args uiprotocol.TasksSubmitArgs, bound *codingBoardBinding) *uiprotocol.Problem {
	ledger := s.cfg.SuiteBilling
	invocation := bound.spec.InvocationID
	if ledger == nil || invocation == "" {
		return nil
	}
	if bound.replayed {
		_, err := ledger.Lookup(ctx, s.boardWorkspaceID(), invocation)
		if errors.Is(err, suitebilling.ErrNotFound) {
			return nil
		}
		if err != nil {
			return suiteBillingProblem(err)
		}
	}
	if !isCodingSuiteBound(bound.goal) {
		return suiteBillingProblem(suitebilling.ErrConflict)
	}
	args.RequestID = ""
	args.APIVersion = ""
	args.ExpectedBackendInstanceID = ""
	raw, err := json.Marshal(struct {
		Args     uiprotocol.TasksSubmitArgs
		GoalRev  string
		SuiteRef string
	}{args, bound.spec.GoalRevision, bound.goal.Suite.Digest})
	if err != nil {
		return suiteBillingProblem(err)
	}
	_, created, err := s.admitSuiteCall(ctx, suitebilling.Request{
		InvocationID: invocation, Target: codingBillableEntry, Selection: bound.spec.SuiteTarget,
		Authorization: "coding:" + bound.goal.ID + ":" + bound.spec.GoalRevision,
		InputDigest:   suitebilling.Digest(raw),
	})
	if err == nil && !created && !bound.replayed {
		err = suitebilling.ErrConflict
	}
	if err != nil {
		return suiteBillingProblem(err)
	}
	return nil
}

func (s *Service) checkCodingCallContinuation(ctx context.Context, invocation string) *uiprotocol.Problem {
	ledger := s.cfg.SuiteBilling
	if ledger == nil {
		return nil
	}
	missing := func() *uiprotocol.Problem {
		return problem(uiprotocol.CodeConflict, "原任务没有可核对的账本受理记录，只能查看历史回执。", false)
	}
	if invocation == "" {
		return missing()
	}
	call, err := ledger.Lookup(ctx, s.boardWorkspaceID(), invocation)
	if errors.Is(err, suitebilling.ErrNotFound) {
		return missing()
	}
	if err == nil {
		err = ledger.CheckContinuation(ctx, call.Request)
	}
	if err != nil {
		return suiteBillingProblem(err)
	}
	return nil
}

func (s *Service) noteCodingSubmitUncertain(ctx context.Context, bound *codingBoardBinding, command string) {
	if !bound.replayed {
		s.logSuiteBillingError(s.recordSuiteOutcome(ctx, bound.spec.InvocationID, codingBillableEntry, bound.spec.SuiteTarget, suitebilling.Unknown, "coding-submit:"+command, ""))
	}
}

func (s *Service) deferCodingCall(ctx context.Context, view taskruntime.TaskView, runID string) {
	s.logSuiteBillingError(s.recordSuiteOutcome(ctx, view.CodingInvocationID, codingBillableEntry, view.CodingSuiteTarget, suitebilling.Unknown, "coding-unrecorded:"+runID, ""))
}

func (s *Service) reconcileCodingCall(ctx context.Context, view taskruntime.TaskView, runID string) {
	status := suitebilling.Failed
	evidence := "coding-terminal:" + runID
	switch {
	case codingDeliverable(view):
		status = suitebilling.Succeeded
		evidence = "coding-verification:" + runID + ":" + suitebilling.Digest([]byte(view.CodingSOP.SnapshotDigest+"\x00"+
			view.CodingSOP.PatchDigest+"\x00"+view.Verification.VerifierDigest))
	case view.Failure != nil && view.Failure.Kind == taskruntime.FailureInterrupted:
		status = suitebilling.Unknown
	case view.Stage == taskruntime.StageCanceled:
		status = suitebilling.Canceled
	}
	s.logSuiteBillingError(s.recordSuiteOutcome(ctx, view.CodingInvocationID, codingBillableEntry, view.CodingSuiteTarget, status, evidence, ""))
}

func (s *Service) recordSuiteOutcome(ctx context.Context, invocation string, target resource.SuiteVersionRef, selection resource.SuiteTarget, status suitebilling.Status, evidence, inputDigest string) error {
	ledger := s.cfg.SuiteBilling
	if ledger == nil || invocation == "" {
		return nil
	}
	// A lost HTTP reply must not cancel reconciliation of an independently completed result.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	call, err := ledger.Lookup(ctx, s.boardWorkspaceID(), invocation)
	if errors.Is(err, suitebilling.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if selection.Pin.InstallationID != "" {
		target = selection.Pin.Version
	}
	legacy := selection.Pin.InstallationID == "" && legacyBillingEntry(call.Request.Target, target)
	if (!legacy && call.Request.Target != target) || call.Request.Selection != selection ||
		(inputDigest != "" && call.Request.InputDigest != inputDigest) {
		return suitebilling.ErrConflict
	}
	if call.Status == suitebilling.Succeeded || call.Status == suitebilling.Failed || call.Status == suitebilling.Canceled ||
		(call.Status == suitebilling.Unknown && status == suitebilling.Unknown) {
		if status == suitebilling.Succeeded && (call.Status != status || call.Evidence != evidence) {
			return suitebilling.ErrConflict
		}
		return nil
	}
	_, err = ledger.RecordOutcome(ctx, suitebilling.Outcome{
		Request: call.Request, ReceiptID: call.ID, Status: status, Evidence: strings.TrimSpace(evidence),
	})
	return err
}

func legacyBillingEntry(previous, current resource.SuiteVersionRef) bool {
	if previous.SuiteKey != current.SuiteKey || previous.Revision != current.Revision {
		return false
	}
	return (current == codingBillableEntry && previous.Entry == "execute") ||
		(current == presalesBillableEntry && previous.Entry == "recommend")
}

func (s *Service) logSuiteBillingError(err error) {
	if err != nil {
		s.logger.Warn("套件核算仍待核对", "reason", err)
	}
}

type presalesBillingError struct {
	err  error
	prob *uiprotocol.Problem
}

func (e *presalesBillingError) Error() string {
	if e.prob != nil {
		return e.prob.Message
	}
	return e.err.Error()
}
func (e *presalesBillingError) Unwrap() error { return e.err }

func (s *Service) preparePresalesBilling(opts *suiterun.PresalesOptions, goalID string, business presalesBusinessContext) {
	opts.SuiteTarget = business.selected
	if opts.Scope == nil || opts.Scope.SyntheticDemo {
		return
	}
	scope := opts.Scope
	authorization := "presales:" + goalID + ":" + suitebilling.Digest([]byte(scope.Store+"\x00"+scope.Team))
	opts.Admit = func(ctx context.Context, invocation, digest string) error {
		if !business.replay {
			selected, prob := s.resolveBusinessSuite(ctx, business.cat, business.caller(), presalesSuiteHandler, resource.SuiteTarget{})
			if prob != nil {
				return &presalesBillingError{prob: prob}
			}
			if selected != business.selected {
				return &presalesBillingError{err: suitebilling.ErrConflict}
			}
		}
		if s.cfg.SuiteBilling == nil {
			return nil
		}
		_, created, err := s.admitSuiteCall(ctx, suitebilling.Request{
			InvocationID: invocation, Target: presalesBillableEntry, Selection: business.selected, Authorization: authorization, InputDigest: digest,
		})
		if err == nil && !created {
			err = suitebilling.ErrConflict
		}
		if err != nil {
			return &presalesBillingError{err: err}
		}
		return nil
	}
}

func (s *Service) reconcilePresalesCall(ctx context.Context, st *goalbook.Store, goalID string, out suiterun.Outcome, check *uiprotocol.PresalesDeliveryCheckOut) *uiprotocol.Problem {
	if s.cfg.SuiteBilling == nil || out.InvocationID == "" || out.RunID == "" {
		return nil
	}
	goal, err := st.GetGoal(goalID)
	if err != nil {
		return boardProblem(err)
	}
	run, found := findGoalRun(goal, out.RunID)
	if !found || run.InvocationID != out.InvocationID || run.Kind != uiprotocol.SuiteCustomerServiceID {
		return suiteBillingProblem(suitebilling.ErrConflict)
	}
	status, evidence := suitebilling.Unknown, "presales-pending:"+run.RunID
	switch {
	case run.Status == "succeeded" && check != nil && check.Valid && !check.Withdrawn && check.DeliveryID == out.DeliveryID:
		delivery, exists := findDeliveryByID(goal, out.DeliveryID)
		if !exists || delivery.RunID != run.RunID || delivery.InvocationID != run.InvocationID ||
			delivery.SuiteTarget != run.SuiteTarget || delivery.SourceRevision != check.CurrentRevision {
			return suiteBillingProblem(suitebilling.ErrConflict)
		}
		if out.Replayed {
			if err := s.checkPresalesReplayBilling(ctx, delivery); err != nil {
				return suiteBillingProblem(err)
			}
		}
		status, evidence = suitebilling.Succeeded, presalesVerificationEvidence(out.DeliveryID, check.CurrentRevision)
	case run.Status == "canceled":
		status, evidence = suitebilling.Canceled, "presales-terminal:"+run.RunID
	case run.Status == "failed" || run.Status == "denied" || (check != nil && check.Withdrawn && check.DeliveryID == out.DeliveryID):
		status, evidence = suitebilling.Failed, "presales-terminal:"+run.RunID
	}
	if err := s.recordSuiteOutcome(ctx, run.InvocationID, presalesBillableEntry, run.SuiteTarget, status, evidence, run.ContextDigest); err != nil {
		return suiteBillingProblem(err)
	}
	return nil
}

func (s *Service) checkPresalesReplayBilling(ctx context.Context, delivery goalbook.Delivery) error {
	manifest, valid := parsePresalesDeliveryManifest(delivery)
	if !valid {
		return suitebilling.ErrConflict
	}
	if manifest.Synthetic {
		return nil
	}
	ledger := s.cfg.SuiteBilling
	call, err := ledger.Lookup(ctx, s.boardWorkspaceID(), delivery.InvocationID)
	if errors.Is(err, suitebilling.ErrNotFound) {
		return suitebilling.ErrConflict
	}
	if err != nil {
		return err
	}
	return ledger.CheckResultAccess(ctx, call.Request)
}

func presalesVerificationEvidence(deliveryID, revision string) string {
	return "presales-verification:" + deliveryID + ":" + suitebilling.Digest([]byte(revision))
}
