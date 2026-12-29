package backend

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"

	"teda/internal/goalbook"
	"teda/internal/runmodel"
	"teda/internal/taskruntime"
	"teda/internal/uiprotocol"
	"teda/internal/verification"
)

const (
	maxDeliveryRetestCacheEntries = 256
	// 交付报告由受信 applier 写入运行私有目录，复测回执缓存回收后按此上限有界重读。
	maxDeliveryReportBytes = 8 << 20
)

var deliveryApplyIDPattern = regexp.MustCompile(`^apply-[a-z0-9][a-z0-9-]{0,47}$`)

// CodingDeliveryPreviewService 定义提供给 T63 与正式路由/网页路由接入的精确服务端交付复测与只读预览接口。
// 所有入参仅携带服务端签发的不透明引用与运行绑定，绝不接收网页传入的任何路径参数。
type CodingDeliveryPreviewService interface {
	VerifyCodingDelivery(ctx context.Context, args uiprotocol.TaskDeliveryRetestArgs) (uiprotocol.TaskDeliveryRetestOut, *uiprotocol.Problem)
	ListCodingDeliveryPreview(ctx context.Context, args uiprotocol.TaskDeliveryPreviewListArgs) (uiprotocol.TaskDeliveryPreviewListOut, *uiprotocol.Problem)
	ReadCodingDeliveryPreview(ctx context.Context, args uiprotocol.TaskDeliveryPreviewReadArgs) (uiprotocol.TaskDeliveryPreviewReadOut, *uiprotocol.Problem)
	OpenCodingDeliveryPreviewFS(ctx context.Context, req CodingDeliveryPreviewFSRequest) (*verification.PreviewFS, *uiprotocol.Problem)
}

var _ CodingDeliveryPreviewService = (*Service)(nil)

// CodingDeliveryPreviewFSRequest 是提供给 T63 进程内工具适配器打开独立副本只读预览句柄的受信入参。
// 不包含任何目录或路径参数，全部定位由服务端按 task_id + run + 已核验候选在私有存储内解析。
type CodingDeliveryPreviewFSRequest struct {
	ExpectedBackendInstanceID string
	TaskID                    string
	ExpectedRun               string
	ExpectedCandidateID       string
	ExpectedPatchDigest       string
	ExpectedVerifierDigest    string
	ExpectedWorkspaceRef      string
	ExpectedGoalID            string
	ApplyID                   string
}

type deliveryRunKey struct {
	instanceID string
	taskID     string
	run        string
}

type deliveryReceiptKey struct {
	instanceID     string
	taskID         string
	run            string
	candidateID    string
	patchDigest    string
	verifierDigest string
	applyID        string
}

type deliveryRetestReceipt struct {
	verified  bool
	persisted bool
	out       uiprotocol.TaskDeliveryRetestOut
}

// deliveryRetestJob 表示同一运行的一次独立副本复测执行。复测与请求生命周期解耦：
// 请求可以先返回“仍在执行”，后台任务继续完成并落盘回执，后续相同命令的请求加入同一任务或读取回执，
// 绝不因网络超时而重新执行容器检查。
type deliveryRetestJob struct {
	done     chan struct{}
	detached atomic.Bool
	out      uiprotocol.TaskDeliveryRetestOut
	prob     *uiprotocol.Problem
}

type deliveryRetestStore struct {
	mu       sync.Mutex
	jobs     map[deliveryRunKey]*deliveryRetestJob
	receipts map[deliveryReceiptKey]deliveryRetestReceipt
	// order 记录回执写入顺序，仅用于有界回收；持久报告可重读，因此回收不会重放执行副作用。
	order []deliveryReceiptKey
}

var deliveryRetests = &deliveryRetestStore{
	jobs:     map[deliveryRunKey]*deliveryRetestJob{},
	receipts: map[deliveryReceiptKey]deliveryRetestReceipt{},
}

// inFlight 只读查询同一运行的复测任务是否仍在途，不创建也不等待任务。
func (d *deliveryRetestStore) inFlight(key deliveryRunKey) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	_, ok := d.jobs[key]
	return ok
}

// startOrJoin 原子地为同一运行创建复测任务，或返回已经在执行的任务。
func (d *deliveryRetestStore) startOrJoin(key deliveryRunKey) (*deliveryRetestJob, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if job, ok := d.jobs[key]; ok {
		return job, false
	}
	job := &deliveryRetestJob{done: make(chan struct{})}
	d.jobs[key] = job
	return job, true
}

// finishJob 在结果写入后移除任务并唤醒所有等待者；后续请求改走持久回执重放。
func (d *deliveryRetestStore) finishJob(key deliveryRunKey, job *deliveryRetestJob) {
	d.mu.Lock()
	if d.jobs[key] == job {
		delete(d.jobs, key)
	}
	d.mu.Unlock()
	close(job.done)
}

func deliveryJobResult(job *deliveryRetestJob) (uiprotocol.TaskDeliveryRetestOut, *uiprotocol.Problem) {
	if job.prob != nil {
		return uiprotocol.TaskDeliveryRetestOut{}, job.prob
	}
	return cloneDeliveryRetestOut(job.out), nil
}

func (d *deliveryRetestStore) getReceipt(key deliveryReceiptKey) (deliveryRetestReceipt, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	rec, ok := d.receipts[key]
	return rec, ok
}

func deliveryReportDigest(res verification.DeliveryApplyResult) string {
	cp := res
	cp.ReportDigest = ""
	raw, err := json.MarshalIndent(cp, "", "  ")
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// readDeliveryReportFile 读取运行私有目录中的持久交付报告，并复核其自洽摘要；
// 任何非普通文件、超限、解析失败或摘要不符都按篡改拒绝，绝不触发重跑。
func readDeliveryReportFile(path string) (verification.DeliveryApplyResult, error) {
	fi, err := os.Lstat(path)
	if err != nil {
		return verification.DeliveryApplyResult{}, err
	}
	if !fi.Mode().IsRegular() {
		return verification.DeliveryApplyResult{}, fmt.Errorf("%w: delivery report is not a regular file", verification.ErrTampered)
	}
	if fi.Size() > maxDeliveryReportBytes {
		return verification.DeliveryApplyResult{}, fmt.Errorf("%w: delivery report exceeds size limit", verification.ErrTampered)
	}
	f, err := os.Open(path)
	if err != nil {
		return verification.DeliveryApplyResult{}, err
	}
	defer f.Close()
	ofi, err := f.Stat()
	if err != nil {
		return verification.DeliveryApplyResult{}, err
	}
	if !ofi.Mode().IsRegular() || ofi.Size() > maxDeliveryReportBytes {
		return verification.DeliveryApplyResult{}, fmt.Errorf("%w: delivery report is not a bounded regular file", verification.ErrTampered)
	}
	raw, err := io.ReadAll(io.LimitReader(f, maxDeliveryReportBytes+1))
	if err != nil {
		return verification.DeliveryApplyResult{}, err
	}
	if len(raw) > maxDeliveryReportBytes {
		return verification.DeliveryApplyResult{}, fmt.Errorf("%w: delivery report exceeds size limit", verification.ErrTampered)
	}
	var res verification.DeliveryApplyResult
	if err := json.Unmarshal(raw, &res); err != nil {
		return verification.DeliveryApplyResult{}, fmt.Errorf("%w: invalid delivery report: %v", verification.ErrTampered, err)
	}
	if !verification.IsSHA256Hex(res.ReportDigest) || deliveryReportDigest(res) != res.ReportDigest {
		return verification.DeliveryApplyResult{}, fmt.Errorf("%w: delivery report digest mismatch", verification.ErrTampered)
	}
	if !res.Verdict.Known() {
		return verification.DeliveryApplyResult{}, fmt.Errorf("%w: delivery report has unknown verdict", verification.ErrTampered)
	}
	return res, nil
}

func (s *Service) deliveryReportPath(guard validatedDeliveryGuard) (string, error) {
	taskDir := strings.TrimSpace(guard.dc.TaskDir)
	applyID := strings.TrimSpace(guard.canonicalApplyID)
	if taskDir == "" || !deliveryApplyIDPattern.MatchString(applyID) {
		return "", nil
	}
	dir := filepath.Join(taskDir, "delivery", applyID)
	rel, err := filepath.Rel(taskDir, dir)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("%w: delivery report path escapes task dir", verification.ErrTampered)
	}
	return filepath.Join(dir, "delivery-report.json"), nil
}

// readPersistedDeliveryResult 读取由受信 applier 在独立副本复测结束时落盘的持久报告。
// 报告必须与当前运行的候选、补丁、基线和验收器绑定完全一致，否则按篡改拒绝而非重跑。
func (s *Service) readPersistedDeliveryResult(guard validatedDeliveryGuard) (verification.DeliveryApplyResult, bool, error) {
	path, err := s.deliveryReportPath(guard)
	if err != nil || path == "" {
		return verification.DeliveryApplyResult{}, false, err
	}
	res, err := readDeliveryReportFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return verification.DeliveryApplyResult{}, false, nil
	}
	if err != nil {
		return verification.DeliveryApplyResult{}, false, err
	}
	switch {
	case res.ApplyID != guard.canonicalApplyID,
		string(res.TaskID) != guard.dc.TaskID,
		string(res.Run) != string(guard.dc.Candidate.Run),
		string(res.Candidate) != string(guard.dc.Candidate.ID),
		res.PatchDigest != guard.dc.Candidate.PatchDigest,
		res.BaselineDigest != guard.dc.Candidate.BaselineDigest,
		res.VerifierDigest != guard.verifierDigest:
		return verification.DeliveryApplyResult{}, false, fmt.Errorf("%w: delivery report binding mismatch", verification.ErrTampered)
	}
	return res, true, nil
}

// loadDeliveryReceipt 先查生命周期内有界缓存，未命中时回读运行私有目录中的持久报告；
// 缓存回收因此不会重放已执行的复测副作用。
func (s *Service) loadDeliveryReceipt(guard validatedDeliveryGuard) (deliveryRetestReceipt, bool, error) {
	key := guard.receiptKey(s.instanceID)
	if rec, ok := deliveryRetests.getReceipt(key); ok {
		return rec, true, nil
	}
	res, ok, err := s.readPersistedDeliveryResult(guard)
	if err != nil || !ok {
		return deliveryRetestReceipt{}, false, err
	}
	rec := deliveryRetestReceipt{
		verified:  res.Verdict == runmodel.VerdictVerified && res.ScopeOK && res.SourceUntouched,
		persisted: true,
		out:       deliveryOutFromApplyResult(res, guard),
	}
	deliveryRetests.setReceipt(key, rec)
	return rec, true, nil
}

func deliveryOutFromApplyResult(res verification.DeliveryApplyResult, guard validatedDeliveryGuard) uiprotocol.TaskDeliveryRetestOut {
	checks := make([]uiprotocol.TaskDeliveryCheckOut, 0, len(res.Checks))
	for _, c := range res.Checks {
		checks = append(checks, uiprotocol.TaskDeliveryCheckOut{
			Name:      sanitizePublicText(c.Name),
			ExitCode:  c.ExitCode,
			OK:        c.OK,
			Reason:    sanitizePublicText(c.Reason),
			Truncated: c.Truncated,
			Skipped:   sanitizePublicText(c.Skipped),
		})
	}
	return uiprotocol.TaskDeliveryRetestOut{
		Binding: uiprotocol.TaskDeliveryBindingOut{
			TaskID:         string(res.TaskID),
			Run:            string(res.Run),
			CandidateID:    string(res.Candidate),
			WorkspaceRef:   guard.workspace.Ref,
			GoalID:         guard.dc.CodingGoalID,
			GoalRevision:   guard.dc.CodingGoalRevision,
			Baseline:       string(res.Baseline),
			BaselineDigest: res.BaselineDigest,
			TreeDigest:     res.TreeDigest,
			AppliedDigest:  res.AppliedDigest,
			PatchDigest:    res.PatchDigest,
			VerifierDigest: res.VerifierDigest,
			SnapshotDigest: guard.snapshotDigest,
			ApplyID:        res.ApplyID,
			CopyKind:       verification.PreviewCopyApplied,
			ReadOnly:       true,
		},
		ChangedPaths:     sanitizeRelPaths(res.ChangedPaths),
		ScopeOK:          res.ScopeOK,
		ReusedFrozenCopy: res.ReusedFrozenCopy,
		SourceUntouched:  res.SourceUntouched,
		Verdict:          string(res.Verdict),
		Reason:           sanitizePublicText(res.Reason),
		ChecksDigest:     res.ChecksDigest,
		ReportDigest:     res.ReportDigest,
		Checks:           checks,
		At:               stamp(res.At),
	}
}

func (d *deliveryRetestStore) setReceipt(key deliveryReceiptKey, rec deliveryRetestReceipt) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if _, exists := d.receipts[key]; !exists {
		d.receipts[key] = rec
		d.order = append(d.order, key)
		d.evictLocked(key)
		return
	}
	d.receipts[key] = rec
}

// evictLocked 保持回执缓存有界。优先回收同实例旧回执，其次回收可由持久报告重读的回执，
// 最后才回收其他实例旧回执；回收只影响缓存，已执行命令仍由持久报告保证不被重放。
func (d *deliveryRetestStore) evictLocked(incoming deliveryReceiptKey) {
	for len(d.receipts) > maxDeliveryRetestCacheEntries {
		evicted := false
		for i, k := range d.order {
			if k == incoming || k.instanceID != incoming.instanceID {
				continue
			}
			if _, ok := d.receipts[k]; ok {
				delete(d.receipts, k)
				d.order = append(d.order[:i], d.order[i+1:]...)
				evicted = true
				break
			}
		}
		if evicted {
			continue
		}
		for i, k := range d.order {
			if k == incoming {
				continue
			}
			if rec, ok := d.receipts[k]; ok && rec.persisted {
				delete(d.receipts, k)
				d.order = append(d.order[:i], d.order[i+1:]...)
				evicted = true
				break
			}
		}
		if evicted {
			continue
		}
		for len(d.order) > 0 {
			k := d.order[0]
			d.order = d.order[1:]
			if k == incoming {
				continue
			}
			if _, ok := d.receipts[k]; ok {
				delete(d.receipts, k)
				evicted = true
				break
			}
		}
		if !evicted {
			return
		}
	}
}

func (t *taskService) deliveryApplier() verification.DeliveryApplier {
	if t == nil {
		return nil
	}
	if t.cfg.DeliveryApplier != nil {
		return t.cfg.DeliveryApplier
	}
	if a, ok := t.cfg.Artifacts.(verification.DeliveryApplier); ok {
		return a
	}
	return nil
}

// treeBudget 返回扫描、复制与独立复测共用的有效树预算；未装配 Store 时取内核默认值。
// 预算来源是共享后台配置的 copy_max_files/copy_max_file_bytes/copy_max_total_bytes。
func (t *taskService) treeBudget() runmodel.TreeBudget {
	if t == nil {
		return runmodel.TreeBudget{}.WithDefaults()
	}
	if b, ok := t.cfg.Artifacts.(interface{ TreeBudget() runmodel.TreeBudget }); ok {
		return b.TreeBudget().WithDefaults()
	}
	return runmodel.TreeBudget{}.WithDefaults()
}

func (t *taskService) previewReader() verification.PreviewReader {
	if t == nil {
		return nil
	}
	if t.cfg.PreviewReader != nil {
		return t.cfg.PreviewReader
	}
	if r, ok := t.cfg.Artifacts.(verification.PreviewReader); ok {
		return r
	}
	return nil
}

type validatedDeliveryGuard struct {
	dc               taskruntime.DeliveryContext
	workspace        *TaskWorkspace
	verifierDigest   string
	snapshotDigest   string
	canonicalApplyID string
	requestedApplyID string
}

type deliveryGuardInput struct {
	expectedBackendInstanceID string
	taskID                    string
	expectedRun               string
	expectedCandidateID       string
	expectedPatchDigest       string
	expectedVerifierDigest    string
	expectedWorkspaceRef      string
	expectedGoalID            string
	applyID                   string
}

func canonicalDeliveryApplyID(dc taskruntime.DeliveryContext) string {
	h := sha256.New()
	fmt.Fprintf(h, "%s|%s|%s|%s", dc.Spec.Task, dc.Spec.Run, dc.Candidate.ID, dc.Candidate.PatchDigest)
	return "apply-" + hex.EncodeToString(h.Sum(nil))[:16]
}

func (g validatedDeliveryGuard) runKey(instanceID string) deliveryRunKey {
	return deliveryRunKey{
		instanceID: instanceID,
		taskID:     g.dc.TaskID,
		run:        string(g.dc.Candidate.Run),
	}
}

func (g validatedDeliveryGuard) receiptKey(instanceID string) deliveryReceiptKey {
	return deliveryReceiptKey{
		instanceID:     instanceID,
		taskID:         g.dc.TaskID,
		run:            string(g.dc.Candidate.Run),
		candidateID:    string(g.dc.Candidate.ID),
		patchDigest:    g.dc.Candidate.PatchDigest,
		verifierDigest: g.verifierDigest,
		applyID:        g.canonicalApplyID,
	}
}

func (s *Service) validateDeliveryGuard(ctx context.Context, in deliveryGuardInput) (validatedDeliveryGuard, *uiprotocol.Problem) {
	return s.validateDeliveryGuardMode(ctx, in, false)
}

// validateDeliveryGuardMode 的内部 allowReviewPending 仅供独立只读候选取件使用；
// 旧复测、预览与签收路径固定为 false，保持 dc.Deliverable 守卫与决定状态不变。
func (s *Service) validateDeliveryGuardMode(ctx context.Context, in deliveryGuardInput, allowReviewPending bool) (validatedDeliveryGuard, *uiprotocol.Problem) {
	if s == nil || s.tasks == nil {
		return validatedDeliveryGuard{}, taskUnavailable("后台没有任务运行时。")
	}
	if s.isClosed() {
		return validatedDeliveryGuard{}, problem(uiprotocol.CodeInvalidState, "后台已关闭。", false)
	}
	if prob := s.tasks.require(); prob != nil {
		return validatedDeliveryGuard{}, prob
	}
	// 实例校验先于任何任务状态或副本读取；调用方显式给出实例标识时必须精确匹配当前后台实例。
	if in.expectedBackendInstanceID != "" {
		if prob := guardInstance(s.instanceID, strings.TrimSpace(in.expectedBackendInstanceID)); prob != nil {
			return validatedDeliveryGuard{}, prob
		}
	}
	if !taskIDPattern.MatchString(in.taskID) {
		return validatedDeliveryGuard{}, taskInvalid("task_id 不合法。")
	}
	expRun := strings.TrimSpace(in.expectedRun)
	if !taskRunIDPattern.MatchString(expRun) {
		return validatedDeliveryGuard{}, taskInvalid("expected_run 必须提供且为合法运行标识。")
	}
	expCand := strings.TrimSpace(in.expectedCandidateID)
	if expCand != "" && !taskCandIDPattern.MatchString(expCand) {
		return validatedDeliveryGuard{}, taskInvalid("expected_candidate_id 不合法。")
	}
	expPatch := strings.TrimSpace(in.expectedPatchDigest)
	if expPatch != "" && !verification.IsSHA256Hex(expPatch) {
		return validatedDeliveryGuard{}, taskInvalid("expected_patch_digest 不合法。")
	}
	expVer := strings.TrimSpace(in.expectedVerifierDigest)
	expWS := strings.TrimSpace(in.expectedWorkspaceRef)
	expGoal := strings.TrimSpace(in.expectedGoalID)
	reqApplyID := strings.TrimSpace(in.applyID)
	if reqApplyID != "" && !deliveryApplyIDPattern.MatchString(reqApplyID) {
		return validatedDeliveryGuard{}, taskInvalid("apply_id 不合法。")
	}

	dc, err := s.tasks.cfg.Runtime.DeliveryContext(ctx, in.taskID, runmodel.RunID(expRun))
	if err != nil {
		return validatedDeliveryGuard{}, deliveryProblem(ctx, err)
	}
	ws := s.tasks.workspaceForRoot(dc.SourceRoot)
	if ws == nil {
		return validatedDeliveryGuard{}, problem(uiprotocol.CodeRegistrationChanged, "任务对应的目标工程未在当前后台登记，拒绝独立副本交付或预览。", false)
	}
	if expWS != "" && ws.Ref != expWS {
		return validatedDeliveryGuard{}, problem(uiprotocol.CodeRevisionMismatch, "目标工程引用与任务登记不符，已拒绝。", false)
	}

	specVerDigest := strings.TrimSpace(dc.Spec.Spec.Verification.Digest)
	verDigest := specVerDigest
	if dc.Verification != nil && strings.TrimSpace(dc.Verification.VerifierDigest) != "" {
		verDigest = strings.TrimSpace(dc.Verification.VerifierDigest)
	}
	// 授权使用原登记摘要。本次绑定摘要用于核对实际结果。
	registered := verifierRegisteredDigest(dc.Spec.Spec.Verification)
	if !s.tasks.deliveryVerifierRegistered(ws, registered, specVerDigest) {
		return validatedDeliveryGuard{}, problem(uiprotocol.CodeRegistrationChanged, "任务对应的验收器登记与当前目标工程绑定不符，拒绝独立副本交付或预览。", false)
	}

	if !dc.Deliverable && !(allowReviewPending && dc.ReadOnlyCandidate) {
		return validatedDeliveryGuard{}, problem(uiprotocol.CodeInvalidState, "任务未通过完整独立验收（或已拒绝/越界），零交付且禁止独立副本应用或预览。", false)
	}
	if dc.IsCodingSOP || dc.CodingGoalID != "" {
		if prob := s.checkCodingSuiteAccess(ctx); prob != nil {
			return validatedDeliveryGuard{}, prob
		}
	}
	if dc.CodingGoalID != "" {
		if expGoal != "" && expGoal != dc.CodingGoalID {
			return validatedDeliveryGuard{}, problem(uiprotocol.CodeRevisionMismatch, "目标引用与任务绑定目标不符，已拒绝。", false)
		}
		st, prob := s.openBoardStore()
		if prob != nil {
			return validatedDeliveryGuard{}, prob
		}
		g, err := st.GetGoal(dc.CodingGoalID)
		if err != nil {
			return validatedDeliveryGuard{}, boardProblem(err)
		}
		if g.Status == goalbook.GoalCanceled {
			return validatedDeliveryGuard{}, problem(uiprotocol.CodeInvalidState, "关联目标已取消，拒绝继续独立副本交付或预览。", false)
		}
		if g.Status != goalbook.GoalActive && g.Status != goalbook.GoalCompleted {
			return validatedDeliveryGuard{}, problem(uiprotocol.CodeInvalidState, "关联目标当前状态不允许独立副本交付或预览。", false)
		}
		if !isCodingSuiteBound(g) {
			return validatedDeliveryGuard{}, problem(uiprotocol.CodeInvalidState, "关联目标已切换绑定套件，旧编码候选已失效。", false)
		}
		if strings.TrimSpace(codingGoalText(g)) != strings.TrimSpace(dc.Spec.Spec.Goal) {
			return validatedDeliveryGuard{}, problem(uiprotocol.CodeRevisionMismatch, "关联目标内容已修订，旧目标候选已失效，请刷新后重新确认。", false)
		}
		latest, hasLink := g.LatestTaskLink(codingSuiteID)
		if !hasLink || latest.TaskID != dc.TaskID {
			return validatedDeliveryGuard{}, problem(uiprotocol.CodeRevisionMismatch, "关联目标已切换到更新的任务，旧目标候选已失效。", false)
		}
		if latest.SpecRevision > 0 && g.SpecRevision > 0 && latest.SpecRevision != g.SpecRevision {
			return validatedDeliveryGuard{}, problem(uiprotocol.CodeRevisionMismatch, "关联目标规格已修订，旧目标候选已失效。", false)
		}
		if boundRev, boundSpecRev, parsed := parseCodingGoalRevision(dc.CodingGoalRevision); parsed {
			if (boundSpecRev > 0 && g.SpecRevision != boundSpecRev) || latest.GoalRevision < boundRev {
				return validatedDeliveryGuard{}, problem(uiprotocol.CodeRevisionMismatch, "关联目标修订已变化，旧目标候选已失效。", false)
			}
		}
		if deliveryWithdrawnOrSuperseded(g, dc.TaskID, dc.Candidate.PatchDigest) {
			return validatedDeliveryGuard{}, problem(uiprotocol.CodeInvalidState, "该交付已撤回或已被更新交付替代，拒绝继续独立副本交付或预览。", false)
		}
	} else if expGoal != "" {
		return validatedDeliveryGuard{}, problem(uiprotocol.CodeRevisionMismatch, "该任务未绑定指定目标，拒绝跨目标预览或复测。", false)
	}

	if expCand != "" && expCand != string(dc.Candidate.ID) {
		return validatedDeliveryGuard{}, problem(uiprotocol.CodeRevisionMismatch, "候选标识与当前运行绑定不符，请刷新后重试。", false)
	}
	if expPatch != "" && expPatch != dc.Candidate.PatchDigest {
		return validatedDeliveryGuard{}, problem(uiprotocol.CodeRevisionMismatch, "补丁摘要与当前运行绑定不符，请刷新后重试。", false)
	}
	if expVer != "" && expVer != verDigest {
		return validatedDeliveryGuard{}, problem(uiprotocol.CodeRevisionMismatch, "验收器摘要与当前运行绑定不符，请刷新后重试。", false)
	}

	canonicalApplyID := canonicalDeliveryApplyID(dc)
	if reqApplyID != "" && reqApplyID != canonicalApplyID {
		return validatedDeliveryGuard{}, problem(uiprotocol.CodeRevisionMismatch, "apply_id 已过期或与当前运行的冻结候选不匹配，请重新核对当前运行绑定。", false)
	}

	snapDigest := ""
	if dc.CodingSOP != nil {
		snapDigest = strings.TrimSpace(dc.CodingSOP.SnapshotDigest)
	}
	return validatedDeliveryGuard{
		dc:               dc,
		workspace:        ws,
		verifierDigest:   verDigest,
		snapshotDigest:   snapDigest,
		canonicalApplyID: canonicalApplyID,
		requestedApplyID: reqApplyID,
	}, nil
}

func (t *taskService) deliveryVerifierRegistered(ws *TaskWorkspace, registered, bound string) bool {
	if registered == "" {
		registered = bound
	}
	if registered == "" {
		return false
	}
	for _, vRef := range t.boundVerifiers[ws.Ref] {
		if v := t.verifiers[vRef]; v != nil && verifierRegisteredDigest(v.Profile) == registered {
			return true
		}
	}
	return false
}

func deliveryWithdrawnOrSuperseded(g goalbook.Goal, taskID, patchDigest string) bool {
	patchDigest = strings.TrimSpace(patchDigest)
	matched := false
	for _, d := range g.Deliveries {
		if d.TaskID != taskID {
			continue
		}
		if patchDigest != "" {
			patchMatched := false
			for _, art := range d.Artifacts {
				if art.Kind == "patch" && strings.TrimSpace(art.Digest) == patchDigest {
					patchMatched = true
					break
				}
			}
			if !patchMatched {
				continue
			}
		}
		matched = true
		if d.Status == goalbook.DeliveryReady {
			return false
		}
	}
	return matched
}

// VerifyCodingDelivery 复用已封存基线、冻结候选与固定验收器，在隔离独立副本上应用补丁并复测产出报告；
// 绝不修改原始工程，绝不在宿主执行用户代码，保留原验收结论。同一候选命令只执行一次：重复调用在实时
// 只读核对原工程无漂移、验收器测试树未变且已封存副本未被篡改后，直接返回生命周期内回执或持久报告，
// 不重放容器执行等副作用；不同运行、候选的合法复测互不占用固定次数，不设永久拒绝上限。
//
// 复测执行与请求生命周期解耦：容器检查可能远超通用 RPC 截止，请求等待结束时只返回可重试的
// DeliveryPending，后台任务继续完成并落盘回执；之后相同实例、任务、运行、候选、补丁与验收摘要的
// 请求会加入同一任务或读取同一回执，绝不把网络超时固化成业务失败，也不重新执行检查。
func (s *Service) VerifyCodingDelivery(
	ctx context.Context,
	args uiprotocol.TaskDeliveryRetestArgs,
) (uiprotocol.TaskDeliveryRetestOut, *uiprotocol.Problem) {
	var out uiprotocol.TaskDeliveryRetestOut
	input := deliveryGuardInput{
		expectedBackendInstanceID: args.ExpectedBackendInstanceID,
		taskID:                    args.TaskID,
		expectedRun:               args.ExpectedRun,
		expectedCandidateID:       args.ExpectedCandidateID,
		expectedPatchDigest:       args.ExpectedPatchDigest,
		expectedVerifierDigest:    args.ExpectedVerifierDigest,
		expectedWorkspaceRef:      args.ExpectedWorkspaceRef,
		expectedGoalID:            args.ExpectedGoalID,
		applyID:                   args.ApplyID,
	}
	guard, prob := s.validateDeliveryGuard(ctx, input)
	if prob != nil {
		return out, prob
	}
	applier := s.tasks.deliveryApplier()
	if applier == nil {
		return out, taskUnavailable("后台未配置独立副本应用与复测能力。")
	}

	if args.LookupOnly {
		// 只读核对：在途直接回报等待状态，否则只读回执与漂移；不创建、不加入、不等待任务，也不触发执行。
		if deliveryRetests.inFlight(guard.runKey(s.instanceID)) {
			return out, deliveryPendingProblem(ctx)
		}
		out, prob = s.resolveDeliveryRetest(ctx, guard, args)
		if prob == nil {
			if _, postProb := s.validateDeliveryGuard(ctx, input); postProb != nil {
				prob = postProb
			}
		}
		return out, prob
	}

	runKey := guard.runKey(s.instanceID)
	s.deliveryJobMu.Lock()
	if s.deliveryJobClosed {
		s.deliveryJobMu.Unlock()
		return out, problem(uiprotocol.CodeDependencyUnavailable, "后台正在关闭，未启动独立副本复测。", true)
	}
	job, created := deliveryRetests.startOrJoin(runKey)
	if created {
		s.deliveryJobWg.Add(1)
	}
	s.deliveryJobMu.Unlock()

	if created {
		go s.runDeliveryRetestJob(s.deliveryJobCtx, input, guard, args, job)
	} else if !job.detached.Load() {
		// 原请求仍在线时保持既有并发语义：立即返回 Busy，不排队占用其他 RPC。
		return out, problem(uiprotocol.CodeBusy, "当前运行的独立副本复测正在执行中，请勿并发重复触发。", true)
	}

	select {
	case <-job.done:
		return deliveryJobResult(job)
	case <-ctx.Done():
		select {
		case <-job.done:
			return deliveryJobResult(job)
		default:
			// 请求断开或达到本函数的独立等待上限：标记原请求已离开，后台任务继续执行。
			job.detached.Store(true)
			return out, deliveryPendingProblem(ctx)
		}
	}
}

// runDeliveryRetestJob 在后台执行一次复测对账；结果无论成败都先写入任务再唤醒等待者。
// 返回前再次核对运行绑定与撤权状态，确保长时间检查期间发生的撤权不会把旧结果交还给请求。
func (s *Service) runDeliveryRetestJob(
	ctx context.Context,
	input deliveryGuardInput,
	guard validatedDeliveryGuard,
	args uiprotocol.TaskDeliveryRetestArgs,
	job *deliveryRetestJob,
) {
	defer s.deliveryJobWg.Done()
	defer func() {
		if r := recover(); r != nil {
			job.out, job.prob = uiprotocol.TaskDeliveryRetestOut{}, problem(uiprotocol.CodeInternal, "独立副本复测后台任务异常终止。", false)
		}
		deliveryRetests.finishJob(guard.runKey(s.instanceID), job)
	}()
	out, prob := s.resolveDeliveryRetest(ctx, guard, args)
	if prob == nil {
		if _, postProb := s.validateDeliveryGuard(ctx, input); postProb != nil {
			prob = postProb
		}
	}
	job.out, job.prob = out, prob
}

// resolveDeliveryRetest 执行回执查询、只读漂移核对与独立副本复测；由后台任务调用，
// 因此不读取请求 ctx，容器检查不会因调用方断线而被取消。
func (s *Service) resolveDeliveryRetest(
	ctx context.Context,
	guard validatedDeliveryGuard,
	args uiprotocol.TaskDeliveryRetestArgs,
) (uiprotocol.TaskDeliveryRetestOut, *uiprotocol.Problem) {
	var out uiprotocol.TaskDeliveryRetestOut
	receiptKey := guard.receiptKey(s.instanceID)
	// 同一命令只执行一次：先查生命周期内有界回执，未命中时回读运行私有目录中的持久报告。
	// 缓存回收或实例重启都不会让已执行的复测再次产生容器执行等副作用。
	rec, hasRec, recErr := s.loadDeliveryReceipt(guard)
	if recErr != nil {
		return out, deliveryProblem(ctx, recErr)
	}
	if hasRec {
		if err := verifySourceMatchesBaselineBudget(ctx, guard.dc.SourceRoot, guard.dc.Candidate.BaselineDigest, s.tasks.treeBudget()); err != nil {
			return out, deliveryProblem(ctx, err)
		}
		if err := verifyVerifierTreeMatchesBudget(guard.dc, guard.verifierDigest, s.tasks.treeBudget()); err != nil {
			return out, deliveryProblem(ctx, err)
		}
		if reader := s.tasks.previewReader(); reader != nil {
			if _, err := reader.ListPreview(ctx, verification.PreviewRequest{
				Spec:                   guard.dc.Spec,
				Candidate:              guard.dc.Candidate,
				ExpectedPatchDigest:    guard.dc.Candidate.PatchDigest,
				ExpectedVerifierDigest: guard.verifierDigest,
				ApplyID:                guard.canonicalApplyID,
				MaxFiles:               1,
			}); err != nil {
				return out, deliveryProblem(ctx, err)
			}
		}
		replayed := cloneDeliveryRetestOut(rec.out)
		replayed.ReusedFrozenCopy = true
		return replayed, nil
	}

	// 只读核对未命中回执：不执行、不新建任务，直接以未找到拒绝。
	if args.LookupOnly {
		return out, problem(uiprotocol.CodeNotFound, "尚无可核实的复测回执，执行状态未知。本次核对没有启动复测。", false)
	}

	// 显式指定 apply_id 但本实例尚无已核验回执时，只允许针对磁盘已存在且校验通过的封存副本复核，
	// 绝不接受尚未签发的 apply_id 借机新建副本。
	if guard.requestedApplyID != "" {
		reader := s.tasks.previewReader()
		if reader == nil {
			return out, problem(uiprotocol.CodeNotFound, "请求的 apply_id 尚无已封存独立副本，请先执行首次复测。", false)
		}
		if _, err := reader.ListPreview(ctx, verification.PreviewRequest{
			Spec:                   guard.dc.Spec,
			Candidate:              guard.dc.Candidate,
			ExpectedPatchDigest:    guard.dc.Candidate.PatchDigest,
			ExpectedVerifierDigest: guard.verifierDigest,
			ApplyID:                guard.canonicalApplyID,
			MaxFiles:               1,
		}); err != nil {
			return out, problem(uiprotocol.CodeNotFound, "请求的 apply_id 尚无已封存独立副本或已失效，请先执行首次复测。", false)
		}
	}

	// 执行前先做只读原工程基线与测试树漂移核对，避免无意义的写盘与容器启动。
	if err := verifySourceMatchesBaselineBudget(ctx, guard.dc.SourceRoot, guard.dc.Candidate.BaselineDigest, s.tasks.treeBudget()); err != nil {
		return out, deliveryProblem(ctx, err)
	}
	if err := verifyVerifierTreeMatchesBudget(guard.dc, guard.verifierDigest, s.tasks.treeBudget()); err != nil {
		return out, deliveryProblem(ctx, err)
	}

	applier := s.tasks.deliveryApplier()
	if applier == nil {
		return out, taskUnavailable("后台未配置独立副本应用与复测能力。")
	}
	res, err := s.tasks.cfg.Runtime.VerifyDeliveryInIsolatedCopy(ctx, taskruntime.DeliveryVerifyRequest{
		TaskID:                 guard.dc.TaskID,
		ExpectedRun:            guard.dc.Candidate.Run,
		ExpectedCandidateID:    guard.dc.Candidate.ID,
		ExpectedPatchDigest:    guard.dc.Candidate.PatchDigest,
		ExpectedVerifierDigest: guard.verifierDigest,
		ApplyID:                guard.canonicalApplyID,
		ReuseFrozenCopy:        args.ReuseFrozenCopy,
	}, applier)
	if err != nil {
		return out, deliveryProblem(ctx, err)
	}

	out = deliveryOutFromApplyResult(res, guard)
	verified := res.Verdict == runmodel.VerdictVerified && res.ScopeOK && res.SourceUntouched
	persistedRes, persistedOK, persistedErr := s.readPersistedDeliveryResult(guard)
	deliveryRetests.setReceipt(receiptKey, deliveryRetestReceipt{
		verified:  verified,
		persisted: persistedErr == nil && persistedOK && persistedRes.ReportDigest == out.ReportDigest,
		out:       cloneDeliveryRetestOut(out),
	})
	return out, nil
}

func deliveryPendingProblem(ctx context.Context) *uiprotocol.Problem {
	_ = ctx
	return problem(uiprotocol.CodeDeliveryPending,
		"独立副本复测仍在后台执行，尚未产生最终结论；请使用相同任务、运行、补丁与验收摘要稍后重试查询，不会重复执行。", true)
}

func (s *Service) guardPreviewAppliedReceipt(ctx context.Context, guard validatedDeliveryGuard) *uiprotocol.Problem {
	if guard.requestedApplyID == "" {
		return nil
	}
	rec, hasRec, err := s.loadDeliveryReceipt(guard)
	if err != nil {
		return deliveryProblem(ctx, err)
	}
	if hasRec && !rec.verified {
		return problem(uiprotocol.CodeInvalidState, "该 apply_id 对应的独立副本复测未通过或原工程已漂移，禁止预览未核验副本。", false)
	}
	return nil
}

// ListCodingDeliveryPreview 返回运行绑定的目标工程独立副本有界只读预览文件索引，供网页与 T63 使用。
// 不接受任何路径参数，返回不透明 file_ref 与不含宿主路径的工程内相对展示名；绝不触发重跑或写盘。
func (s *Service) ListCodingDeliveryPreview(
	ctx context.Context,
	args uiprotocol.TaskDeliveryPreviewListArgs,
) (uiprotocol.TaskDeliveryPreviewListOut, *uiprotocol.Problem) {
	var out uiprotocol.TaskDeliveryPreviewListOut
	if args.MaxFiles < 0 {
		return out, taskInvalid("max_files 不能为负数。")
	}
	guard, prob := s.validateDeliveryGuard(ctx, deliveryGuardInput{
		expectedBackendInstanceID: args.ExpectedBackendInstanceID,
		taskID:                    args.TaskID,
		expectedRun:               args.ExpectedRun,
		expectedCandidateID:       args.ExpectedCandidateID,
		expectedPatchDigest:       args.ExpectedPatchDigest,
		expectedVerifierDigest:    args.ExpectedVerifierDigest,
		expectedWorkspaceRef:      args.ExpectedWorkspaceRef,
		expectedGoalID:            args.ExpectedGoalID,
		applyID:                   args.ApplyID,
	})
	if prob != nil {
		return out, prob
	}
	if prob := s.guardPreviewAppliedReceipt(ctx, guard); prob != nil {
		return out, prob
	}
	reader := s.tasks.previewReader()
	if reader == nil {
		return out, taskUnavailable("后台未配置独立副本只读预览能力。")
	}

	idx, err := reader.ListPreview(ctx, verification.PreviewRequest{
		Spec:                   guard.dc.Spec,
		Candidate:              guard.dc.Candidate,
		ExpectedPatchDigest:    guard.dc.Candidate.PatchDigest,
		ExpectedVerifierDigest: guard.verifierDigest,
		ApplyID:                guard.requestedApplyID,
		MaxFiles:               args.MaxFiles,
	})
	if err != nil {
		return out, deliveryProblem(ctx, err)
	}
	patchSummaries := s.loadCandidatePatchSummaries(ctx, guard)
	events := s.loadTaskEventsForC1(ctx, guard.dc.TaskID)
	files := make([]uiprotocol.TaskDeliveryPreviewFileOut, 0, len(idx.Files))
	for _, f := range idx.Files {
		item := projectPreviewFileOut(f)
		if ps, ok := patchSummaries[item.RelPath]; ok {
			item.Additions = ps.Additions
			item.Deletions = ps.Deletions
		}
		if item.Changed {
			item.AnchorEventSeq = findEventSeqForRelPath(events, item.RelPath)
		}
		files = append(files, item)
	}
	return uiprotocol.TaskDeliveryPreviewListOut{
		Binding:    projectPreviewBindingOut(idx.Binding, guard),
		Files:      files,
		TotalFiles: idx.TotalFiles,
		Truncated:  idx.Truncated,
	}, nil
}

// ReadCodingDeliveryPreview 仅按服务端签发的不透明 file_ref 有界只读读取独立副本文件片段，
// 每次读取均核对运行绑定与实际文件 SHA-256，绝不接受网页传入路径，绝不触发重跑或写盘。
func (s *Service) ReadCodingDeliveryPreview(
	ctx context.Context,
	args uiprotocol.TaskDeliveryPreviewReadArgs,
) (uiprotocol.TaskDeliveryPreviewReadOut, *uiprotocol.Problem) {
	var out uiprotocol.TaskDeliveryPreviewReadOut
	if !verification.IsValidPreviewFileRef(args.FileRef) {
		return out, taskInvalid("file_ref 必须为服务端签发的不透明预览引用。")
	}
	if args.MaxBytes < 0 {
		return out, taskInvalid("max_bytes 不能为负数。")
	}
	guard, prob := s.validateDeliveryGuard(ctx, deliveryGuardInput{
		expectedBackendInstanceID: args.ExpectedBackendInstanceID,
		taskID:                    args.TaskID,
		expectedRun:               args.ExpectedRun,
		expectedCandidateID:       args.ExpectedCandidateID,
		expectedPatchDigest:       args.ExpectedPatchDigest,
		expectedVerifierDigest:    args.ExpectedVerifierDigest,
		expectedWorkspaceRef:      args.ExpectedWorkspaceRef,
		expectedGoalID:            args.ExpectedGoalID,
		applyID:                   args.ApplyID,
	})
	if prob != nil {
		return out, prob
	}
	if prob := s.guardPreviewAppliedReceipt(ctx, guard); prob != nil {
		return out, prob
	}
	reader := s.tasks.previewReader()
	if reader == nil {
		return out, taskUnavailable("后台未配置独立副本只读预览能力。")
	}

	page, err := reader.ReadPreviewFile(ctx, verification.PreviewReadRequest{
		PreviewRequest: verification.PreviewRequest{
			Spec:                   guard.dc.Spec,
			Candidate:              guard.dc.Candidate,
			ExpectedPatchDigest:    guard.dc.Candidate.PatchDigest,
			ExpectedVerifierDigest: guard.verifierDigest,
			ApplyID:                guard.requestedApplyID,
		},
		FileRef:  args.FileRef,
		Offset:   args.Offset,
		MaxBytes: args.MaxBytes,
		UTF8Text: true,
	})
	if err != nil {
		return out, deliveryProblem(ctx, err)
	}
	if page.Entry.Binary || !verification.IsValidUTF8Text(page.Data) {
		return out, deliveryProblem(ctx, verification.ErrNonUTF8Content)
	}
	if !page.EOF && page.NextOffset <= args.Offset {
		return out, deliveryProblem(ctx, verification.ErrTampered)
	}
	fileOut := projectPreviewFileOut(page.Entry)
	var unifiedDiff string
	var anchorSeq uint64
	if fileOut.Changed {
		patchSummaries := s.loadCandidatePatchSummaries(ctx, guard)
		if ps, ok := patchSummaries[fileOut.RelPath]; ok {
			fileOut.Additions = ps.Additions
			fileOut.Deletions = ps.Deletions
			unifiedDiff = ps.UnifiedDiff
		}
		anchorSeq = findEventSeqForRelPath(s.loadTaskEventsForC1(ctx, guard.dc.TaskID), fileOut.RelPath)
		fileOut.AnchorEventSeq = anchorSeq
	}
	return uiprotocol.TaskDeliveryPreviewReadOut{
		Binding:        projectPreviewBindingOut(page.Binding, guard),
		File:           fileOut,
		Data:           string(page.Data),
		UnifiedDiff:    unifiedDiff,
		AnchorEventSeq: anchorSeq,
		NextOffset:     page.NextOffset,
		EOF:            page.EOF,
	}, nil
}

// OpenCodingDeliveryPreviewFS 为 T63 进程内适配器打开受运行绑定与防篡改约束的有界只读独立副本 PreviewFS 句柄，
// 绝不外泄宿主路径、绝不写原工程或独立副本、绝不在宿主执行不可信代码。
func (s *Service) OpenCodingDeliveryPreviewFS(
	ctx context.Context,
	req CodingDeliveryPreviewFSRequest,
) (*verification.PreviewFS, *uiprotocol.Problem) {
	guard, prob := s.validateDeliveryGuard(ctx, deliveryGuardInput{
		expectedBackendInstanceID: req.ExpectedBackendInstanceID,
		taskID:                    req.TaskID,
		expectedRun:               req.ExpectedRun,
		expectedCandidateID:       req.ExpectedCandidateID,
		expectedPatchDigest:       req.ExpectedPatchDigest,
		expectedVerifierDigest:    req.ExpectedVerifierDigest,
		expectedWorkspaceRef:      req.ExpectedWorkspaceRef,
		expectedGoalID:            req.ExpectedGoalID,
		applyID:                   req.ApplyID,
	})
	if prob != nil {
		return nil, prob
	}
	if prob := s.guardPreviewAppliedReceipt(ctx, guard); prob != nil {
		return nil, prob
	}
	reader := s.tasks.previewReader()
	if reader == nil {
		return nil, taskUnavailable("后台未配置独立副本只读预览能力。")
	}
	pfs, err := reader.OpenPreviewFS(ctx, verification.PreviewRequest{
		Spec:                   guard.dc.Spec,
		Candidate:              guard.dc.Candidate,
		ExpectedPatchDigest:    guard.dc.Candidate.PatchDigest,
		ExpectedVerifierDigest: guard.verifierDigest,
		ApplyID:                guard.requestedApplyID,
	})
	if err != nil {
		return nil, deliveryProblem(ctx, err)
	}
	return pfs, nil
}

func cloneDeliveryRetestOut(in uiprotocol.TaskDeliveryRetestOut) uiprotocol.TaskDeliveryRetestOut {
	cp := in
	cp.ChangedPaths = slices.Clone(in.ChangedPaths)
	cp.Checks = slices.Clone(in.Checks)
	return cp
}

// verifySourceMatchesBaseline 按内核默认预算核对原工程与冻结基线摘要。
func verifySourceMatchesBaseline(ctx context.Context, sourceRoot, baselineDigest string) error {
	return verifySourceMatchesBaselineBudget(ctx, sourceRoot, baselineDigest, runmodel.TreeBudget{}.WithDefaults())
}

// verifySourceMatchesBaselineBudget 在只读方式下重算原工程清单并与冻结基线摘要比对。
// 预算不足返回 runmodel.ErrTreeBudgetExceeded（含配置键），绝不冒充“源被修改”；
// 只有内容、路径或节点类型真实变化才返回 verification.ErrSourceChanged。
func verifySourceMatchesBaselineBudget(ctx context.Context, sourceRoot, baselineDigest string, budget runmodel.TreeBudget) error {
	budget = budget.WithDefaults()
	sourceRoot = strings.TrimSpace(sourceRoot)
	baselineDigest = strings.TrimSpace(baselineDigest)
	if sourceRoot == "" || baselineDigest == "" {
		return nil
	}
	absRoot, err := filepath.Abs(sourceRoot)
	if err != nil {
		return fmt.Errorf("%w: %v", verification.ErrSourceChanged, err)
	}
	var m verification.Manifest
	var total int64
	err = filepath.WalkDir(absRoot, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if p == absRoot {
			if !d.IsDir() {
				return verification.ErrSourceChanged
			}
			return nil
		}
		if d.Type()&fs.ModeSymlink != 0 {
			return verification.ErrSourceChanged
		}
		rel, err := filepath.Rel(absRoot, p)
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return verification.ErrSourceChanged
		}
		if d.IsDir() {
			return nil
		}
		if !d.Type().IsRegular() {
			return verification.ErrSourceChanged
		}
		if len(m.Files) >= budget.MaxFiles {
			return budget.Exceeded(runmodel.CopyMaxFilesKey, "source file count exceeds %d during delivery recheck", budget.MaxFiles)
		}
		info, err := d.Info()
		if err != nil || info.Size() > budget.MaxFileBytes {
			if err != nil {
				return err
			}
			return budget.Exceeded(runmodel.CopyMaxFileBytesKey, "source file %s exceeds %d bytes during delivery recheck", filepath.ToSlash(rel), budget.MaxFileBytes)
		}
		f, err := os.Open(p)
		if err != nil {
			return err
		}
		h := sha256.New()
		n, copyErr := io.Copy(h, io.LimitReader(f, budget.MaxFileBytes+1))
		_ = f.Close()
		if copyErr != nil || n > budget.MaxFileBytes {
			if copyErr != nil {
				return copyErr
			}
			return budget.Exceeded(runmodel.CopyMaxFileBytesKey, "source file %s exceeds %d bytes during delivery recheck", filepath.ToSlash(rel), budget.MaxFileBytes)
		}
		total += n
		if total > budget.MaxTotalBytes {
			return budget.Exceeded(runmodel.CopyMaxTotalBytesKey, "source tree exceeds %d bytes during delivery recheck", budget.MaxTotalBytes)
		}
		m.Files = append(m.Files, verification.FileEntry{
			Path:   filepath.ToSlash(rel),
			Mode:   uint32(info.Mode().Perm()),
			Size:   n,
			SHA256: hex.EncodeToString(h.Sum(nil)),
		})
		return nil
	})
	if err != nil {
		if ctx.Err() != nil {
			return err
		}
		if errors.Is(err, runmodel.ErrTreeBudgetExceeded) {
			return err
		}
		return fmt.Errorf("%w: %v", verification.ErrSourceChanged, err)
	}
	sort.Slice(m.Files, func(i, j int) bool { return m.Files[i].Path < m.Files[j].Path })
	if m.Digest() != baselineDigest {
		return fmt.Errorf("%w: original source changed after baseline freeze", verification.ErrSourceChanged)
	}
	return nil
}

// verifyVerifierTreeMatches 按内核默认预算核对验收测试树摘要。
func verifyVerifierTreeMatches(dc taskruntime.DeliveryContext, expectedDigest string) error {
	return verifyVerifierTreeMatchesBudget(dc, expectedDigest, runmodel.TreeBudget{}.WithDefaults())
}

// verifyVerifierTreeMatchesBudget 按有效树预算核对验收测试树摘要，预算不足按预算错误返回而不是篡改。
func verifyVerifierTreeMatchesBudget(dc taskruntime.DeliveryContext, expectedDigest string, budget runmodel.TreeBudget) error {
	profile := dc.Spec.Spec.Verification
	image := profile.Image
	if image == "" {
		image = dc.Spec.Spec.Runtime.Image
	}
	// 目标断言绑定档位的 AllowedPaths 已被本次断言替代，不能直接重算登记摘要；
	// 按原登记摘要（自动登记从固定资料恢复允许路径）核对测试树是否仍然一致。
	if registered := strings.TrimSpace(profile.RegisteredDigest); registered != "" {
		actual, err := verification.RegisteredVerifierDigestWithBudget(profile, image, budget)
		if err != nil {
			if errors.Is(err, runmodel.ErrTreeBudgetExceeded) {
				return err
			}
			return fmt.Errorf("%w: %v", verification.ErrTampered, err)
		}
		if actual != registered {
			return fmt.Errorf("%w: verifier registration changed after task verification", verification.ErrSourceChanged)
		}
		return nil
	}
	expectedDigest = strings.TrimSpace(expectedDigest)
	if expectedDigest == "" {
		return nil
	}
	actual, err := verification.ProfileDigestWithBudget(profile, image, budget)
	if err != nil {
		if errors.Is(err, runmodel.ErrTreeBudgetExceeded) {
			return err
		}
		return fmt.Errorf("%w: %v", verification.ErrTampered, err)
	}
	if actual != expectedDigest {
		return fmt.Errorf("%w: verifier harness changed after task verification", verification.ErrSourceChanged)
	}
	return nil
}

func projectPreviewBindingOut(b verification.PreviewBinding, guard validatedDeliveryGuard) uiprotocol.TaskDeliveryBindingOut {
	return uiprotocol.TaskDeliveryBindingOut{
		TaskID:         string(b.TaskID),
		Run:            string(b.Run),
		CandidateID:    string(b.CandidateID),
		WorkspaceRef:   guard.workspace.Ref,
		GoalID:         guard.dc.CodingGoalID,
		GoalRevision:   guard.dc.CodingGoalRevision,
		Baseline:       string(b.Baseline),
		BaselineDigest: b.BaselineDigest,
		TreeDigest:     b.TreeDigest,
		AppliedDigest:  b.AppliedDigest,
		PatchDigest:    b.PatchDigest,
		VerifierDigest: b.VerifierDigest,
		SnapshotDigest: guard.snapshotDigest,
		ApplyID:        b.ApplyID,
		CopyKind:       b.CopyKind,
		ReadOnly:       true,
	}
}

func projectPreviewFileOut(f verification.PreviewFileEntry) uiprotocol.TaskDeliveryPreviewFileOut {
	return uiprotocol.TaskDeliveryPreviewFileOut{
		FileRef:        f.FileRef,
		RelPath:        f.RelPath,
		Size:           f.Size,
		SHA256:         f.SHA256,
		Changed:        f.Changed,
		InAllowedScope: f.InAllowedScope,
		Binary:         f.Binary,
		MediaType:      f.MediaType,
	}
}

func deliveryProblem(ctx context.Context, err error) *uiprotocol.Problem {
	if err == nil {
		return nil
	}
	if ctx.Err() != nil {
		return mapError(ctx, err, "独立副本操作已取消或超时。")
	}
	switch {
	case errors.Is(err, runmodel.ErrTreeBudgetExceeded):
		return problem(uiprotocol.CodeBudgetExceeded,
			"独立复测扫描超出配置的 copy_max_files / copy_max_file_bytes / copy_max_total_bytes 预算，已拒绝执行，请在共享后台配置中调整后重试。", false)
	case errors.Is(err, verification.ErrSourceChanged):
		return problem(uiprotocol.CodeRevisionMismatch, "原始工程或验收基线自冻结后已发生变更，已拒绝独立副本应用，原工程未作任何修改。", false)
	case errors.Is(err, verification.ErrScopeExceeded):
		return problem(uiprotocol.CodeAccessDenied, "补丁或预览路径超出目标工程允许范围，已拒绝。", false)
	case errors.Is(err, verification.ErrTampered):
		return problem(uiprotocol.CodeEvidenceUnavailable, "独立副本、冻结候选或补丁内容完整性校验未通过，已拒绝。", false)
	case errors.Is(err, verification.ErrUTF8OffsetMisaligned):
		return taskInvalid("读取偏移位于多字节 UTF-8 字符内部，请使用合法字符边界偏移。")
	case errors.Is(err, verification.ErrUTF8WindowTooSmall):
		return taskInvalid("单页字节窗口小于当前 UTF-8 字符长度，无法无损切分，请增大 max_bytes。")
	case errors.Is(err, verification.ErrNonUTF8Content):
		return problem(uiprotocol.CodeInvalidState, "目标文件为二进制或包含非法 UTF-8 字节，文本预览接口已拒绝返回。", false)
	case errors.Is(err, verification.ErrUnsupported):
		return problem(uiprotocol.CodeInvalidState, "存在不支持的二进制差异或超出只读预览上限，已拒绝。", false)
	case errors.Is(err, fs.ErrNotExist):
		return problem(uiprotocol.CodeNotFound, "请求的独立副本或预览文件引用不存在。", false)
	case errors.Is(err, verification.ErrInvalid):
		return taskInvalid("独立副本交付或预览参数不合法。")
	default:
		return taskProblem(err)
	}
}
