package backend

import (
	"context"
	"errors"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"teda/internal/builtins"
	"teda/internal/goalbook"
	"teda/internal/presales"
	"teda/internal/resource"
	"teda/internal/suiterun"
	"teda/internal/uiprotocol"
)

// presalesReplyRead 是 ui.presales.reply.read 的只读入口：
// 只在已认证的网页工程会话内，按请求指定的当前目标、规格、交付和资料版本，读取同版正式原件草稿。
func (s *Service) presalesReplyRead(ctx context.Context, args uiprotocol.PresalesReplyReadArgs) (uiprotocol.PresalesReplyReadOut, *uiprotocol.Problem) {
	var out uiprotocol.PresalesReplyReadOut
	if prob := guardInstance(s.instanceID, args.ExpectedBackendInstanceID); prob != nil {
		return out, prob
	}
	binding, ok := ctx.Value(webProjectReadBindingKey{}).(webProjectReadBinding)
	if !ok || clientChannelOf(ctx) != "web" || binding.scope == "" || binding.active == nil ||
		binding.instanceID != s.instanceID {
		return out, presalesReplyDenied()
	}
	if s.isClosed() || s.workspaceIdentity().ReadOnly || len(s.cfg.AllowFiles) > 0 {
		return out, presalesReplyUnavailable()
	}
	args.GoalID = strings.TrimSpace(args.GoalID)
	args.DeliveryID = strings.TrimSpace(args.DeliveryID)
	args.SourceRevision = strings.TrimSpace(args.SourceRevision)
	args.SourceDigest = strings.TrimSpace(args.SourceDigest)
	args.CommandID = strings.TrimSpace(args.CommandID)
	workspaceID := strings.TrimSpace(args.ExpectedWorkspaceID)
	if workspaceID == "" || workspaceID != binding.workspaceID || binding.workspaceID != s.boardWorkspaceID() {
		return out, presalesReplyDenied()
	}
	if args.GoalID == "" || args.GoalRevision == 0 || args.GoalSpecRevision == 0 ||
		args.DeliveryID == "" || args.DeliveryVersion <= 0 ||
		args.SourceRevision == "" || args.SourceDigest == "" {
		return out, problem(uiprotocol.CodeInvalidArgument, "读取客服答复需要当前目标、规格、交付和资料版本。", false)
	}
	if !binding.active() || ctx.Err() != nil {
		return out, presalesReplySessionChanged()
	}

	g, d, m, receipts, prob := s.presalesReplySnapshot(workspaceID, args)
	if prob != nil {
		return out, prob
	}
	commandID, prob := s.presalesReplyOrigin(workspaceID, g, d, receipts, args)
	if prob != nil {
		return out, prob
	}
	if prob := s.verifyPresalesReplyCurrent(g, d); prob != nil {
		return out, prob
	}

	res, err := resource.OpenReadOnly(ctx, s.boardBuiltinsResourceDir())
	if err != nil {
		return out, presalesReplyUnavailable()
	}
	defer res.Close()
	caller := resource.Caller{Role: resource.RoleReader, WorkspaceID: workspaceID, StoreID: m.Store, TeamID: m.Team}
	if prob := s.checkPresalesQuoteSuite(ctx, res, caller, d); prob != nil {
		return out, prob
	}
	if prob := s.checkPresalesQuoteBilling(ctx, workspaceID, g, d); prob != nil {
		return out, prob
	}

	expiresAt, prob := s.presalesReplyMaterial(ctx, res, workspaceID, g, m)
	if prob != nil {
		return out, prob
	}
	current, currentDelivery, currentManifest, _, prob := s.presalesReplySnapshot(workspaceID, args)
	if prob != nil {
		return out, prob
	}
	if !binding.active() || ctx.Err() != nil {
		return out, presalesReplySessionChanged()
	}
	now := s.presalesNow().UTC()
	if !now.Before(expiresAt) {
		return out, presalesReplyExpired()
	}
	return uiprotocol.PresalesReplyReadOut{
		WorkspaceID: workspaceID, CommandID: commandID, GoalID: current.ID,
		GoalRevision: current.Revision, GoalSpecRevision: current.SpecRevision,
		DeliveryID: currentDelivery.ID, DeliveryVersion: currentDelivery.Version,
		SourceRevision: currentManifest.SourceRevision, SourceDigest: currentManifest.SourceDigest,
		ExpiresAt: expiresAt, Draft: currentDelivery.Draft,
	}, nil
}

func (s *Service) presalesReplySnapshot(workspaceID string, args uiprotocol.PresalesReplyReadArgs) (goalbook.Goal, goalbook.Delivery, presalesDeliveryManifestView, map[string]goalbook.CommandReceipt, *uiprotocol.Problem) {
	var (
		zeroGoal     goalbook.Goal
		zeroDelivery goalbook.Delivery
		zeroManifest presalesDeliveryManifestView
	)
	g, receipts, err := goalbook.ReadWorkspaceGoalReceipts(s.boardStateBaseDir(), workspaceID, args.GoalID, s.cfg.BoardOptions...)
	if err != nil {
		return zeroGoal, zeroDelivery, zeroManifest, nil, boardProblem(err)
	}
	if g.Revision != args.GoalRevision {
		return zeroGoal, zeroDelivery, zeroManifest, nil, errBoardRevisionMismatch()
	}
	if g.SpecRevision != args.GoalSpecRevision {
		return zeroGoal, zeroDelivery, zeroManifest, nil, problem(uiprotocol.CodeRevisionMismatch, "目标规格修订已变化，请刷新后重新读取。", false)
	}
	if g.Suite == nil || g.Suite.SuiteID != builtins.SuiteCustomerServiceID || g.Status == goalbook.GoalCanceled {
		return zeroGoal, zeroDelivery, zeroManifest, nil, presalesReplyDenied()
	}
	latest, ok := latestPresalesDelivery(g)
	if !ok || latest.ID != args.DeliveryID || latest.Version != args.DeliveryVersion ||
		(latest.Status != goalbook.DeliveryReady && latest.Status != goalbook.DeliveryDraft) ||
		latest.SuiteID != g.Suite.SuiteID || latest.SuiteRevision != g.Suite.SuiteRevision ||
		strings.TrimSpace(latest.Draft) == "" {
		return zeroGoal, zeroDelivery, zeroManifest, nil, presalesReplyDenied()
	}
	if latest.SourceRevision != args.SourceRevision || latest.SourceDigest != args.SourceDigest {
		return zeroGoal, zeroDelivery, zeroManifest, nil, problem(uiprotocol.CodeConflict, "客服资料修订已变化，请刷新后重新读取。", false)
	}
	m, ok := presalesQuoteManifest(*latest)
	if !ok || m.SourceRevision != args.SourceRevision || m.SourceDigest != args.SourceDigest {
		return zeroGoal, zeroDelivery, zeroManifest, nil, presalesReplyDenied()
	}
	return g, *latest, m, receipts, nil
}

func (s *Service) presalesReplyOrigin(workspaceID string, g goalbook.Goal, d goalbook.Delivery, receipts map[string]goalbook.CommandReceipt, args uiprotocol.PresalesReplyReadArgs) (string, *uiprotocol.Problem) {
	data, err := readGoalStartReceiptFile(filepath.Join(s.boardStateBaseDir(), workspaceID, goalStartReceiptFileName))
	if err != nil {
		return "", presalesReplyUnavailable()
	}
	initialMatches := func(key string) bool {
		rec, ok := data.Receipts[key]
		if !ok || key != rec.CommandID || rec.CommandID == "" || !rec.Completed ||
			rec.WorkspaceID != workspaceID || rec.SuiteID != builtins.SuiteCustomerServiceID ||
			rec.SuiteRevision != g.Suite.SuiteRevision || rec.GoalID != g.ID || rec.ResultID != d.ID {
			return false
		}
		return verifyPresalesReplyInitial(g, d, rec, receipts)
	}
	answerMatches := func(commandID string) bool {
		return verifyPresalesReplyAnswer(g, d, receipts, commandID)
	}
	matched := ""
	count := 0
	for key := range data.Receipts {
		if initialMatches(key) {
			matched, count = key, count+1
		}
	}
	for key, rec := range receipts {
		if rec.Operation == "answer_question" && answerMatches(key) {
			matched, count = key, count+1
		}
	}
	if count == 0 {
		return "", presalesReplyDenied()
	}
	if count > 1 {
		return "", problem(uiprotocol.CodeConflict, "匹配到多条答复或启动来源，无法唯一确定答复原件。", false)
	}
	if args.CommandID != "" && args.CommandID != matched {
		return "", presalesReplyDenied()
	}
	return matched, nil
}

func (s *Service) verifyPresalesReplyCurrent(g goalbook.Goal, d goalbook.Delivery) *uiprotocol.Problem {
	if q := g.PendingQuestion; q != nil {
		skippableScore := q.Kind == goalbook.QuestionScore && q.Subject == suiterun.PresalesScoreSubject &&
			q.Score != nil && q.Score.DeliveryID == d.ID && q.Score.DeliveryVersion == d.Version && q.Score.AllowSkip
		if !skippableScore {
			return presalesReplyDenied()
		}
	}
	target := -1
	for i := range g.Runs {
		if g.Runs[i].RunID == d.RunID {
			target = i
			break
		}
	}
	if target < 0 {
		return presalesReplyDenied()
	}
	for i := target + 1; i < len(g.Runs); i++ {
		r := g.Runs[i]
		if r.RunID != d.RunID && r.Kind == builtins.SuiteCustomerServiceID && strings.TrimSpace(r.InvocationID) != "" {
			return presalesReplyDenied()
		}
	}
	return nil
}

func verifyPresalesReplyInitial(g goalbook.Goal, d goalbook.Delivery, rec goalStartReceipt, receipts map[string]goalbook.CommandReceipt) bool {
	if d.RunID == "" || d.InvocationID == "" || g.Suite == nil {
		return false
	}
	cmdRec, ok := receipts[rec.CommandID]
	if !ok || cmdRec.CommandID != rec.CommandID || cmdRec.Operation != "start_run" ||
		cmdRec.TargetID != g.ID || cmdRec.ResultID != d.RunID {
		return false
	}
	run := presalesReplyRun(g, d.RunID)
	return run != nil && verifyPresalesReplyRunBinding(g, d, *run)
}

func verifyPresalesReplyAnswer(g goalbook.Goal, d goalbook.Delivery, receipts map[string]goalbook.CommandReceipt, answerCmd string) bool {
	if answerCmd == "" || g.Suite == nil || g.SpecRevision == 0 || d.RunID == "" || d.InvocationID == "" {
		return false
	}
	ansRec, ok := receipts[answerCmd]
	if !ok || ansRec.CommandID != answerCmd || ansRec.Operation != "answer_question" ||
		ansRec.TargetID != g.ID || ansRec.ResultID == "" {
		return false
	}
	var q *goalbook.Question
	for i := range g.QuestionHistory {
		if g.QuestionHistory[i].ID == ansRec.ResultID {
			q = &g.QuestionHistory[i]
			break
		}
	}
	if q == nil || q.ID != ansRec.ResultID || q.GoalID != g.ID || q.Status != goalbook.QuestionAnswered ||
		q.Answer == nil || q.Answer.Canceled || q.Kind == goalbook.QuestionScore || q.Kind == goalbook.QuestionSecret ||
		q.Continuation != nil || q.QuestionRevision == 0 || q.SpecRevision != g.SpecRevision || q.GoalRevision == 0 ||
		!suiterun.IsPresalesClarifySubject(q.Subject) || ansRec.Revision <= q.GoalRevision {
		return false
	}
	startCmd := answerCmd + ":continue"
	startRec, ok := receipts[startCmd]
	if !ok || startRec.CommandID != startCmd || startRec.Operation != "start_run" ||
		startRec.TargetID != g.ID || startRec.ResultID == "" || startRec.ResultID != d.RunID {
		return false
	}
	startCount := 0
	for key, rec := range receipts {
		if rec.Operation == "start_run" && rec.TargetID == g.ID && rec.ResultID == d.RunID {
			if key != startCmd || rec.CommandID != startCmd {
				return false
			}
			startCount++
		}
	}
	if startCount != 1 {
		return false
	}
	finishCmd := answerCmd + ":continue:finish"
	finishRec, ok := receipts[finishCmd]
	if !ok || finishRec.CommandID != finishCmd || finishRec.Operation != "finish_run" ||
		finishRec.TargetID != g.ID || finishRec.ResultID == "" || finishRec.ResultID != d.ID {
		return false
	}
	run := presalesReplyRun(g, d.RunID)
	if run == nil || !verifyPresalesReplyRunBinding(g, d, *run) {
		return false
	}
	if startRec.Revision != run.GoalRevision+1 || run.GoalRevision != ansRec.Revision ||
		finishRec.Revision != d.GoalRevision+1 || d.GoalRevision < startRec.Revision {
		return false
	}
	return true
}

func presalesReplyRun(g goalbook.Goal, runID string) *goalbook.RunRecord {
	for i := range g.Runs {
		if g.Runs[i].RunID == runID {
			return &g.Runs[i]
		}
	}
	return nil
}

func verifyPresalesReplyRunBinding(g goalbook.Goal, d goalbook.Delivery, run goalbook.RunRecord) bool {
	return run.Status == "succeeded" && run.SpecRevision != 0 && run.SpecRevision == g.SpecRevision &&
		run.Kind == builtins.SuiteCustomerServiceID && run.InvocationID != "" && run.InvocationID == d.InvocationID &&
		run.SuiteID == g.Suite.SuiteID && run.SuiteRevision == g.Suite.SuiteRevision &&
		d.SuiteID == g.Suite.SuiteID && d.SuiteRevision == g.Suite.SuiteRevision &&
		run.SuiteTarget == d.SuiteTarget
}

// presalesReplyMaterial 在资料写短锁内核验当前正式授权、归属、精确发布来源与有效期；不持锁执行外部调用。
func (s *Service) presalesReplyMaterial(
	ctx context.Context,
	res *resource.Service,
	workspaceID string,
	g goalbook.Goal,
	m presalesDeliveryManifestView,
) (time.Time, *uiprotocol.Problem) {
	unlock := presalesWriteLocks.lock(workspaceID)
	defer unlock()
	if ctx.Err() != nil {
		return time.Time{}, mapError(ctx, ctx.Err(), "读取客服答复原件已取消。")
	}
	if presales.PlatformStoreID(m.Store) {
		scopeState, prob := s.loadPresalesGoalDemandStateReadOnly()
		if prob != nil {
			return time.Time{}, presalesReplyUnavailable()
		}
		if source := scopeState.Sources[g.ID]; source.Store != m.Store || source.Team != m.Team {
			return time.Time{}, presalesReplyDenied()
		}
	}
	state, prob := s.loadPresalesStateReadOnly()
	if prob != nil {
		return time.Time{}, presalesReplyUnavailable()
	}
	if state.Mode != uiprotocol.PresalesModeFormal || state.ActiveStore != m.Store || state.ActiveTeam != m.Team {
		return time.Time{}, presalesReplyDenied()
	}
	store, err := s.openPresalesLocalStoreService(res, nil)
	if err != nil {
		return time.Time{}, presalesReplyUnavailable()
	}
	snapshot, err := store.ReadPublishedStore(ctx, m.Store, m.Team)
	if errors.Is(err, presales.ErrForbidden) || errors.Is(err, presales.ErrStoreScope) {
		return time.Time{}, presalesReplyDenied()
	}
	if err != nil {
		return time.Time{}, presalesReplyUnavailable()
	}
	if snapshot.Store != m.Store || snapshot.Material.Team != m.Team || snapshot.Source != m.Source ||
		strconv.Itoa(snapshot.Revision) != m.SourceRevision || snapshot.SourceDigest != m.SourceDigest {
		return time.Time{}, problem(uiprotocol.CodeConflict, "客服资料修订或来源已变化，请刷新后重新读取。", false)
	}
	if !s.presalesNow().UTC().Before(snapshot.Material.ExpiresAt) {
		return time.Time{}, presalesReplyExpired()
	}
	return snapshot.Material.ExpiresAt, nil
}

func presalesReplyDenied() *uiprotocol.Problem {
	return problem(uiprotocol.CodeAccessDenied, "当前网页会话、目标、交付或授权已失效，不能读取客服答复原件。", false)
}

func presalesReplyUnavailable() *uiprotocol.Problem {
	return problem(uiprotocol.CodeDependencyUnavailable, "无法读取同版客服资料原件，答复暂不可用。", true)
}

func presalesReplyExpired() *uiprotocol.Problem {
	return problem(uiprotocol.CodeSnapshotExpired, "客服资料已过有效期，不能读取答复原件。", false)
}

func presalesReplySessionChanged() *uiprotocol.Problem {
	return problem(uiprotocol.CodeBackendChanged, "网页会话已变更，不能读取客服答复原件。", false)
}
