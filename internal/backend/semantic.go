package backend

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"teda/internal/diagnostic"
	"teda/internal/session"
	"teda/internal/uiprotocol"
)

// 模型分析计划的容量与有效期。计划只在本进程内存中短期保留，不落数据库。
const (
	// MaxSemanticPlans 是同时保留的计划数上限。
	MaxSemanticPlans = 32
	// SemanticPlanTTL 是计划有效期，不超过 10 分钟。
	SemanticPlanTTL = 10 * time.Minute
)

// semanticPlan 是一次已准备但尚未发送的模型分析。
type semanticPlan struct {
	ref           string
	digest        string
	prepared      *diagnostic.PreparedAnalysis
	snapshotRef   string
	contentDigest string
	owner         string
	createdAt     time.Time
}

// SemanticRuntime 持有模型分析的 prepare/submit 两阶段状态。
// 它与 Service 的快照、来源状态分离，只通过 Service 的只读查询确认快照与授权仍然有效。
type SemanticRuntime struct {
	s *Service

	mu       sync.Mutex
	plans    map[string]*semanticPlan
	ttl      time.Duration
	maxPlans int
	closed   bool
}

// NewSemanticRuntime 为一个 Service 建立模型分析运行时。
func NewSemanticRuntime(s *Service) *SemanticRuntime {
	return &SemanticRuntime{
		s:        s,
		plans:    map[string]*semanticPlan{},
		ttl:      SemanticPlanTTL,
		maxPlans: MaxSemanticPlans,
	}
}

// Capabilities 说明当前模型分析是否可用以及计划容量。
func (r *SemanticRuntime) Capabilities() uiprotocol.SemanticCapabilities {
	if r == nil {
		return uiprotocol.SemanticCapabilities{}
	}
	return uiprotocol.SemanticCapabilities{
		ModelConfigured: diagnostic.ModelConfigured(),
		MaxPlans:        r.maxPlans,
		PlanTTLSeconds:  int(r.ttl / time.Second),
	}
}

// Close 丢弃全部未消费的计划；已发出的请求不受影响。
func (r *SemanticRuntime) Close() {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.closed = true
	r.plans = map[string]*semanticPlan{}
}

// purgeLocked 回收过期计划，并保证计划数不超过上限。
func (r *SemanticRuntime) purgeLocked(now time.Time) {
	evictBoundedMap(r.plans, r.maxPlans, r.ttl, now, func(p *semanticPlan) time.Time { return p.createdAt })
}

// Prepare 冻结一次模型分析的输入并返回短期不透明 plan_ref；本阶段不发出任何模型请求。
func (r *SemanticRuntime) Prepare(ctx context.Context, in uiprotocol.DiagnosisPrepareArgs) (uiprotocol.DiagnosisPrepareOut, *uiprotocol.Problem) {
	var out uiprotocol.DiagnosisPrepareOut
	if r == nil || r.s == nil {
		return out, problem(uiprotocol.CodeCapabilityUnavailable, "模型分析运行时不可用。", false)
	}
	if strings.TrimSpace(in.SnapshotRef) == "" {
		return out, problem(uiprotocol.CodeInvalidArgument, "snapshot_ref 必填。", false)
	}
	if in.Turn < 0 {
		return out, problem(uiprotocol.CodeInvalidArgument, "turn 不能为负数。", false)
	}
	entry, prob := r.s.requireSnapshot(in.SnapshotRef)
	if prob != nil {
		return out, prob
	}
	if in.Turn != 0 && !slices.Contains(entry.turnNumbers, in.Turn) {
		return out, problem(uiprotocol.CodeInvalidArgument, "turn 在本快照中没有对应回合。", false)
	}
	if err := ctx.Err(); err != nil {
		return out, mapError(ctx, err, "请求已取消。")
	}

	prepared, err := diagnostic.PrepareAnalysis(entry.snap, in.Turn)
	if err != nil {
		// 缺配置或没有可发送证据时不可用；不猜测模型与地址，也不回显底层错误。
		return out, problem(uiprotocol.CodeCapabilityUnavailable, "模型分析当前不可用。", false)
	}
	displayed := refsDTO(prepared.Refs())

	now := time.Now()
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return out, problem(uiprotocol.CodeCapabilityUnavailable, "模型分析运行时已关闭。", false)
	}
	r.purgeLocked(now)
	plan := &semanticPlan{
		ref:           "plan-" + randomHex(12),
		digest:        prepared.Digest(),
		prepared:      prepared,
		snapshotRef:   entry.ref,
		contentDigest: entry.snap.ID,
		owner:         r.s.instanceID,
		createdAt:     now,
	}
	r.plans[plan.ref] = plan

	return uiprotocol.DiagnosisPrepareOut{
		PlanRef:    plan.ref,
		PlanDigest: plan.digest,
		Destination: uiprotocol.SemanticDestination{
			Host:        prepared.Destination(),
			Model:       prepared.Model(),
			ConfigStamp: prepared.Stamp(),
		},
		DisplayedRefs: displayed,
		Scope: uiprotocol.PlanScope{
			SnapshotRef:   entry.ref,
			ContentDigest: entry.snap.ID,
			Turn:          in.Turn,
			LineKind:      entry.lineKind,
			RefCount:      len(displayed),
			RequestBytes:  prepared.RequestBytes(),
		},
		ScopeSummary:     fmt.Sprintf("回合 %d，实际发送 %d 处证据摘录，共 %d 字节。", in.Turn, len(displayed), prepared.RequestBytes()),
		ExpiresInSeconds: int(r.ttl / time.Second),
	}, nil
}

// Submit 在全部校验通过后一次性消费计划，并用准备时冻结的请求体发送一次。
// 任何一项不满足都不发出请求，也不自动重试。
func (r *SemanticRuntime) Submit(ctx context.Context, in uiprotocol.DiagnosisSubmitArgs) (uiprotocol.DiagnosisSubmitOut, *uiprotocol.Problem) {
	var out uiprotocol.DiagnosisSubmitOut
	if r == nil || r.s == nil {
		return out, problem(uiprotocol.CodeCapabilityUnavailable, "模型分析运行时不可用。", false)
	}
	if strings.TrimSpace(in.PlanRef) == "" || strings.TrimSpace(in.PlanDigest) == "" {
		return out, problem(uiprotocol.CodeInvalidArgument, "plan_ref 与 plan_digest 必填。", false)
	}
	if !in.Consent {
		return out, problem(uiprotocol.CodeConsentRequired, "没有取得明确同意，已拒绝发送。", false)
	}
	if err := ctx.Err(); err != nil {
		return out, mapError(ctx, err, "请求已取消。")
	}

	plan, prob := r.take(ctx, in)
	if prob != nil {
		return out, prob
	}

	report, err := plan.prepared.Send(ctx)
	if err != nil {
		if errors.Is(err, diagnostic.ErrReplyRejected) {
			return out, problem(uiprotocol.CodeModelRejected, "模型结论未通过校验，已拒绝采纳。", false)
		}
		if ctx.Err() != nil {
			// 请求可能已经发出；计划已消费，不会自动重试，也不宣称撤回。
			return out, problem(uiprotocol.CodeCanceled, "请求已取消；模型调用可能已经发出，不会自动重试。", false)
		}
		return out, problem(uiprotocol.CodeDependencyUnavailable, "模型调用未完成。", true)
	}

	return uiprotocol.DiagnosisSubmitOut{
		PlanRef:     plan.ref,
		SnapshotRef: plan.snapshotRef,
		Turn:        report.Turn,
		Findings:    findingsDTO(report.Findings),
		Summary:     safeText(report.Summary),
		SentRefs:    refsDTO(plan.prepared.Refs()),
	}, nil
}

// take 在同一把锁内完成全部校验并一次性消费计划；任何一项失配都返回问题且不发出请求。
func (r *SemanticRuntime) take(ctx context.Context, in uiprotocol.DiagnosisSubmitArgs) (*semanticPlan, *uiprotocol.Problem) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return nil, problem(uiprotocol.CodeCapabilityUnavailable, "模型分析运行时已关闭。", false)
	}
	plan, ok := r.plans[in.PlanRef]
	if !ok {
		return nil, problem(uiprotocol.CodePlanStale, "plan_ref 不存在或已被消费。", false)
	}
	if time.Since(plan.createdAt) > r.ttl {
		delete(r.plans, plan.ref)
		return nil, problem(uiprotocol.CodePlanStale, "计划已过期，请重新准备。", false)
	}
	if plan.digest != in.PlanDigest {
		return nil, problem(uiprotocol.CodePlanMismatch, "plan_digest 与准备时不一致。", false)
	}
	if plan.owner != r.s.instanceID {
		return nil, problem(uiprotocol.CodePlanStale, "计划不属于当前实例。", false)
	}
	if !refsMatch(plan.prepared.Refs(), in.DisplayedRefs) {
		return nil, problem(uiprotocol.CodePlanMismatch, "displayed_refs 与准备时展示的引用不一致。", false)
	}
	entry, ok := r.s.lookupSnapshot(plan.snapshotRef)
	if !ok || entry.snap == nil || entry.snap.ID != plan.contentDigest {
		delete(r.plans, plan.ref)
		return nil, problem(uiprotocol.CodeSnapshotExpired, "快照已失效，请重新打开。", false)
	}
	if src, ok := r.s.lookupSource(entry.src.ref); !ok || src != entry.src {
		return nil, problem(uiprotocol.CodeAccessDenied, "该快照的读授权已失效。", false)
	}
	if !plan.prepared.CurrentConfigMatches() {
		return nil, problem(uiprotocol.CodePlanStale, "模型配置已变化，请重新准备。", false)
	}
	if err := ctx.Err(); err != nil {
		return nil, mapError(ctx, err, "请求已取消。")
	}
	// 全部校验通过：一次性消费，之后重复提交必然失败且不再发请求。
	delete(r.plans, plan.ref)
	return plan, nil
}

// refsMatch 要求展示的引用与实际发送的引用逐条对应（按 line 与 turn 精确匹配，
// 不只比较数量）。displayed_refs 中的 call_id 已遮蔽时只按 line 与 turn 匹配；
// 未遮蔽且非空时必须与后台私有引用一致。
func refsMatch(prepared []session.EvidenceRef, displayed []uiprotocol.Ref) bool {
	if len(prepared) != len(displayed) {
		return false
	}
	used := make([]bool, len(prepared))
	for _, d := range displayed {
		found := false
		for i, p := range prepared {
			if used[i] || p.Line != d.Line || p.Turn != d.Turn {
				continue
			}
			if d.CallID != "" && !d.CallIDRedacted && d.CallID != p.CallID {
				continue
			}
			used[i] = true
			found = true
			break
		}
		if !found {
			return false
		}
	}
	return true
}
