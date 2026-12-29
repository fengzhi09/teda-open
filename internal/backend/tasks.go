package backend

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"teda/internal/goalcheck"
	"teda/internal/roleprompt"
	"teda/internal/runmodel"
	"teda/internal/taskruntime"
	"teda/internal/uiprotocol"
	"teda/internal/verification"
)

// 任务读取边界。
const (
	taskMaxDeadlineSeconds = math.MaxInt64 / int64(time.Second)
	taskDefaultPage        = 50
	taskMaxPage            = 200
	taskMaxEventPage       = 500
)

var (
	taskCommandPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]{0,63}$`)
	taskIDPattern      = regexp.MustCompile(`^t-[0-9a-f]{16}$`)
	taskRunIDPattern   = regexp.MustCompile(`^r-[0-9a-f]{16}$`)
	taskCandIDPattern  = regexp.MustCompile(`^cand-[0-9a-f]{32}$`)
)

// TaskProfile 是后台登记的受信 Agent 档位。HTTP 只能按 Ref 选择。
type TaskProfile struct {
	Ref               string
	Label             string
	Agent             string
	Model             string
	ModelRef          string
	Runtime           runmodel.RuntimeProfile
	NetworkMode       string
	Destination       string
	Available         bool
	UnavailableReason string
}

// TaskReadRoot 是一个可选的只读参考目录。
type TaskReadRoot struct {
	Ref   string
	Label string
	Path  string
}

// TaskWorkspace 是一个可写工程。模型实际写入的是它的私有执行副本。
type TaskWorkspace struct {
	RequiredEvidenceByVerifier map[string][]goalcheck.RequiredCheck
	EvidenceVerifiers          []verification.EvidenceVerifier
	Ref                        string
	Label                      string
	Root                       string
	ReadOnly                   []TaskReadRoot
	VerifierRefs               []string
	CandidateExport            *TaskCandidateExportConfig
}

// TaskCandidateExportConfig 是受信配置显式启用的 Android 候选导出绑定；webkit/网页入口不得读取或覆盖。
type TaskCandidateExportConfig struct {
	VerifierRef    string
	VerifierDigest string
	Image          string
	ToolchainRoot  string
}

// TaskVerifier 是固定的独立验收档位。
type TaskVerifier struct {
	Ref           string
	Label         string
	Profile       runmodel.VerifierProfile
	WorkspaceRefs []string
}

// TasksConfig 是任务运行时的受信启动配置，由 l2config 构造。HTTP 请求不能改变其中任何一项。
// Runtime 的生命周期由启动方持有，后台本身不关闭它。
type TasksConfig struct {
	Runtime         *taskruntime.Runtime
	ProbeL2MCP      runmodel.L2MCPProbe
	Artifacts       verification.ArtifactReader
	DeliveryApplier verification.DeliveryApplier // 可选：为空时自动回退到 Artifacts.(verification.DeliveryApplier)
	PreviewReader   verification.PreviewReader   // 可选：为空时自动回退到 Artifacts.(verification.PreviewReader)
	Profiles        []TaskProfile
	Workspaces      []TaskWorkspace
	Verifiers       []TaskVerifier
	ConfigRevision  string
	Reason          string
	CheckpointPause bool
	// EventBudget 是可选的每任务显式事件次数上限；0 表示不设默认次数上限。
	EventBudget int
	// MaxDeadlineSeconds 是可选的显式任务期限上限（秒）；0 表示不设后台上限。
	MaxDeadlineSeconds int
	// DefaultDeadlineSeconds 是可选的后端明确默认任务期限策略（秒）；0 表示未指定时不设整项任务默认时限。
	DefaultDeadlineSeconds int
	// PermissionMode 为 L2/L1 工具默认授权模式（auto 或 ask），为空时按默认 auto 投影。
	PermissionMode string
	// PermissionBlacklistCount 为当前生效的 L2/L1 黑名单规则数。
	PermissionBlacklistCount int
}

type taskService struct {
	cfg        TasksConfig
	caps       uiprotocol.TasksCapabilities
	profiles   map[string]*TaskProfile
	workspaces map[string]*TaskWorkspace
	verifiers  map[string]*TaskVerifier
	// workspacesByRoot 与 workspacesByCanonRoot 把内核视图里的 source root 还原成登记引用；配置变化时找不到即显示未登记。
	workspacesByRoot      map[string]*TaskWorkspace
	workspacesByCanonRoot map[string]*TaskWorkspace
	workspaceLabels       map[string]string
	workspaceAliases      map[string]taskWorkspaceAlias
	boundVerifiers        map[string][]string
	boundWorkspaces       map[string][]string
	boundPairs            map[string]bool
	configRevision        string
	instanceID            string
}

const ephemeralTaskReason = "执行服务尚未启动。可以在原对话提出任务、查看方案与执行组合并补充要求。明确确认后会自动准备服务并提交任务。如缺少配置或授权，系统会提示。"

// newTaskService 建立任务登记表与工程-验收器绑定索引。cfg 为 nil 表示本后台没有任务运行时。
func newTaskService(cfg *TasksConfig) *taskService {
	t := &taskService{
		profiles:              map[string]*TaskProfile{},
		workspaces:            map[string]*TaskWorkspace{},
		verifiers:             map[string]*TaskVerifier{},
		workspacesByRoot:      map[string]*TaskWorkspace{},
		workspacesByCanonRoot: map[string]*TaskWorkspace{},
		workspaceLabels:       map[string]string{},
		workspaceAliases:      map[string]taskWorkspaceAlias{},
		boundVerifiers:        map[string][]string{},
		boundWorkspaces:       map[string][]string{},
		boundPairs:            map[string]bool{},
	}
	if cfg == nil {
		t.caps = uiprotocol.TasksCapabilities{Mode: uiprotocol.TaskModeNone, Reason: ephemeralTaskReason}
		return t
	}
	t.cfg = *cfg
	t.cfg.Workspaces = slices.Clone(cfg.Workspaces)
	maxDeadline := cfg.MaxDeadlineSeconds
	if maxDeadline < 0 {
		maxDeadline = 0
	}
	eventBudget := cfg.EventBudget
	if eventBudget < 0 {
		eventBudget = 0
	}
	permMode := strings.TrimSpace(cfg.PermissionMode)
	if permMode == "" {
		permMode = "auto"
	}
	t.caps = uiprotocol.TasksCapabilities{
		ExecutionAvailable:       cfg.Runtime != nil,
		Mode:                     uiprotocol.TaskModePersistent,
		Reason:                   cfg.Reason,
		CheckpointPause:          cfg.CheckpointPause,
		EventBudget:              eventBudget,
		MaxDeadlineSeconds:       maxDeadline,
		PermissionMode:           permMode,
		PermissionBlacklistCount: cfg.PermissionBlacklistCount,
	}
	if !t.caps.ExecutionAvailable {
		t.caps.Mode = uiprotocol.TaskModeNone
		if t.caps.Reason == "" {
			t.caps.Reason = "后台没有任务运行时。"
		}
	}
	for i := range t.cfg.Profiles {
		p := &t.cfg.Profiles[i]
		t.profiles[p.Ref] = p
	}
	for i := range t.cfg.Workspaces {
		w := &t.cfg.Workspaces[i]
		t.workspaces[w.Ref] = w
		if w.Root != "" {
			t.workspacesByRoot[w.Root] = w
			if canon := cleanRealPath(w.Root); canon != "" {
				t.workspacesByCanonRoot[canon] = w
				if canon != filepath.Clean(w.Root) {
					if info, err := os.Stat(canon); err == nil && info.IsDir() {
						t.workspaceAliases[w.Ref] = taskWorkspaceAlias{path: w.Root, info: info}
						w.Root = canon
						t.workspacesByRoot[canon] = w
					}
				}
			}
		}
	}
	for i := range t.cfg.Verifiers {
		v := &t.cfg.Verifiers[i]
		t.verifiers[v.Ref] = v
	}
	t.workspaceLabels = disambiguateTaskWorkspaceLabels(t.cfg.Workspaces)
	t.buildBindings()
	if rev := strings.TrimSpace(cfg.ConfigRevision); rev != "" {
		t.configRevision = rev
	} else {
		t.configRevision = t.computeConfigRevision()
	}
	return t
}

func bindingPairKey(wsRef, verRef string) string {
	return wsRef + "\x00" + verRef
}

// buildBindings 构建「编码工程 <-> 固定验收器」合法绑定索引：
// 多工程配置绝不凭数组顺序或同名猜测绑定，仅承认显式声明；
// 旧单工程配置在双方均未声明显式绑定时保持单工程自然归属。
func (t *taskService) buildBindings() {
	addPair := func(wsRef, verRef string) {
		if t.workspaces[wsRef] == nil || t.verifiers[verRef] == nil {
			return
		}
		key := bindingPairKey(wsRef, verRef)
		if t.boundPairs[key] {
			return
		}
		t.boundPairs[key] = true
		t.boundVerifiers[wsRef] = append(t.boundVerifiers[wsRef], verRef)
		t.boundWorkspaces[verRef] = append(t.boundWorkspaces[verRef], wsRef)
	}
	for _, w := range t.cfg.Workspaces {
		for _, vRef := range w.VerifierRefs {
			addPair(w.Ref, vRef)
		}
	}
	for _, v := range t.cfg.Verifiers {
		for _, wRef := range v.WorkspaceRefs {
			addPair(wRef, v.Ref)
		}
	}
	if len(t.cfg.Workspaces) == 1 {
		only := t.cfg.Workspaces[0]
		if len(only.VerifierRefs) == 0 {
			for _, v := range t.cfg.Verifiers {
				if len(v.WorkspaceRefs) == 0 {
					addPair(only.Ref, v.Ref)
				}
			}
		}
	}
	for wsRef := range t.boundVerifiers {
		sort.Strings(t.boundVerifiers[wsRef])
	}
	for verRef := range t.boundWorkspaces {
		sort.Strings(t.boundWorkspaces[verRef])
	}
}

func (t *taskService) isBound(wsRef, verRef string) bool {
	if t == nil {
		return false
	}
	return t.boundPairs[bindingPairKey(wsRef, verRef)]
}

func (t *taskService) workspaceForRoot(root string) *TaskWorkspace {
	if t == nil {
		return nil
	}
	root = strings.TrimSpace(root)
	if root == "" {
		return nil
	}
	if ws := t.workspacesByRoot[root]; ws != nil {
		return ws
	}
	if canon := cleanRealPath(root); canon != "" {
		return t.workspacesByCanonRoot[canon]
	}
	return nil
}

func (t *taskService) workspaceDisplayLabel(w *TaskWorkspace) string {
	if w == nil {
		return "未登记的工程"
	}
	if lbl, ok := t.workspaceLabels[w.Ref]; ok && lbl != "" {
		return lbl
	}
	return sanitizeDisplayLabel(w.Label, w.Ref)
}

// computeConfigRevision 按规范排序计算配置修订摘要：重排数组顺序不改变摘要，
// 变更工程根路径、只读目录、验收器或绑定关系都会使修订立即变化。
func (t *taskService) computeConfigRevision() string {
	h := sha256.New()
	profiles := slices.Clone(t.cfg.Profiles)
	sort.Slice(profiles, func(i, j int) bool { return profiles[i].Ref < profiles[j].Ref })
	for _, p := range profiles {
		fmt.Fprintf(h, "profile=%s|%s|%t\n", p.Ref, p.Runtime.Digest, p.Available)
	}
	workspaces := slices.Clone(t.cfg.Workspaces)
	sort.Slice(workspaces, func(i, j int) bool { return workspaces[i].Ref < workspaces[j].Ref })
	for _, w := range workspaces {
		fmt.Fprintf(h, "workspace=%s|%s|%s\n", w.Ref, t.workspaceDisplayLabel(&w), cleanRealPath(w.Root))
		ros := slices.Clone(w.ReadOnly)
		sort.Slice(ros, func(i, j int) bool { return ros[i].Ref < ros[j].Ref })
		for _, r := range ros {
			fmt.Fprintf(h, "read=%s|%s|%s|%s\n", w.Ref, r.Ref, sanitizeDisplayLabel(r.Label, r.Ref), cleanRealPath(r.Path))
		}
		for _, vRef := range t.boundVerifiers[w.Ref] {
			fmt.Fprintf(h, "binding=%s|%s\n", w.Ref, vRef)
		}
	}
	verifiers := slices.Clone(t.cfg.Verifiers)
	sort.Slice(verifiers, func(i, j int) bool { return verifiers[i].Ref < verifiers[j].Ref })
	for _, v := range verifiers {
		fmt.Fprintf(h, "verifier=%s|%s|%s\n", v.Ref, sanitizeDisplayLabel(v.Label, v.Ref), v.Profile.Digest)
	}
	return "cfg-" + hex.EncodeToString(h.Sum(nil)[:12])
}

func (t *taskService) require() *uiprotocol.Problem {
	if t == nil || t.cfg.Runtime == nil {
		return problem(uiprotocol.CodeCapabilityUnavailable, t.caps.Reason, false)
	}
	return nil
}

func (t *taskService) capabilities() uiprotocol.TasksCapabilities {
	if t == nil {
		return uiprotocol.TasksCapabilities{Mode: uiprotocol.TaskModeNone, Reason: ephemeralTaskReason}
	}
	return t.caps
}

func (t *taskService) options(args uiprotocol.TasksOptionsArgs, wsIdentity uiprotocol.WorkspaceIdentityOut) (uiprotocol.TasksOptionsOut, *uiprotocol.Problem) {
	selectedWS := strings.TrimSpace(args.WorkspaceRef)
	if selectedWS != "" && t.workspaces[selectedWS] == nil {
		return uiprotocol.TasksOptionsOut{}, taskInvalid("workspace_ref 未登记。")
	}
	out := uiprotocol.TasksOptionsOut{
		Profiles:             []uiprotocol.TaskProfileOut{},
		Workspaces:           []uiprotocol.TaskWorkspaceOut{},
		Verifiers:            []uiprotocol.TaskVerifierOut{},
		GoalModes:            []string{},
		Capabilities:         t.capabilities(),
		ConfigRevision:       t.configRevision,
		SelectedWorkspaceRef: selectedWS,
		Workspace:            &wsIdentity,
	}
	for _, p := range t.cfg.Profiles {
		out.Profiles = append(out.Profiles, uiprotocol.TaskProfileOut{
			Ref: p.Ref, Label: p.Label, Agent: p.Agent, Model: p.Model, ModelRef: p.ModelRef, Destination: p.Destination,
			Digest: p.Runtime.Digest, Network: p.Runtime.Network, NetworkMode: p.NetworkMode,
			Available: p.Available, UnavailableReason: p.UnavailableReason,
		})
	}
	var filteredWorkspaces []TaskWorkspace
	for _, w := range t.cfg.Workspaces {
		if selectedWS != "" && w.Ref != selectedWS {
			continue
		}
		filteredWorkspaces = append(filteredWorkspaces, w)
		item := uiprotocol.TaskWorkspaceOut{
			Ref:                        w.Ref,
			Label:                      t.workspaceDisplayLabel(&w),
			ReadOnly:                   []uiprotocol.TaskRefOut{},
			VerifierRefs:               slices.Clone(t.boundVerifiers[w.Ref]),
			RequiredEvidenceByVerifier: protocolRequiredEvidence(w.RequiredEvidenceByVerifier),
		}
		for _, v := range w.EvidenceVerifiers {
			if v.Validate() == nil {
				item.EvidenceVerifiers = append(item.EvidenceVerifiers, uiprotocol.TaskEvidenceVerifierOut{Ref: v.Ref, ToolVersion: v.ToolVersion, Checks: maps.Clone(v.Checks)})
			}
		}
		for _, r := range w.ReadOnly {
			item.ReadOnly = append(item.ReadOnly, uiprotocol.TaskRefOut{Ref: r.Ref, Label: sanitizeDisplayLabel(r.Label, r.Ref)})
		}
		out.Workspaces = append(out.Workspaces, item)
	}
	for _, v := range t.cfg.Verifiers {
		if selectedWS != "" && !t.isBound(selectedWS, v.Ref) {
			continue
		}
		wsRefs := slices.Clone(t.boundWorkspaces[v.Ref])
		item := uiprotocol.TaskVerifierOut{
			Ref:           v.Ref,
			Label:         sanitizeDisplayLabel(v.Label, v.Ref),
			Digest:        v.Profile.Digest,
			AllowedPaths:  slices.Clone(v.Profile.AllowedPaths),
			Checks:        []string{},
			WorkspaceRefs: wsRefs,
			Bound:         len(wsRefs) > 0,
		}
		for _, c := range v.Profile.Checks {
			item.Checks = append(item.Checks, c.Name)
		}
		out.Verifiers = append(out.Verifiers, item)
	}
	for _, w := range filteredWorkspaces {
		ro := make([]uiprotocol.TaskRefOut, 0, len(w.ReadOnly))
		for _, r := range w.ReadOnly {
			ro = append(ro, uiprotocol.TaskRefOut{Ref: r.Ref, Label: sanitizeDisplayLabel(r.Label, r.Ref)})
		}
		wsLabel := t.workspaceDisplayLabel(&w)
		for _, vRef := range t.boundVerifiers[w.Ref] {
			v := t.verifiers[vRef]
			if v == nil {
				continue
			}
			checks := make([]string, 0, len(v.Profile.Checks))
			for _, c := range v.Profile.Checks {
				checks = append(checks, c.Name)
			}
			out.Combinations = append(out.Combinations, uiprotocol.TaskCombinationOut{
				WorkspaceRef:   w.Ref,
				WorkspaceLabel: wsLabel,
				VerifierRef:    v.Ref,
				VerifierLabel:  sanitizeDisplayLabel(v.Label, v.Ref),
				VerifierDigest: v.Profile.Digest,
				ReadOnly:       slices.Clone(ro),
				AllowedPaths:   slices.Clone(v.Profile.AllowedPaths),
				Checks:         checks,
			})
		}
	}
	if t.cfg.Runtime != nil {
		out.GoalModes = append(out.GoalModes, uiprotocol.TaskGoalHost)
	}
	return out, nil
}

// stamp 按网络合同的约定输出时间；零值输出空串，界面据此显示尚未开始。
func stamp(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.Format(time.RFC3339Nano)
}

// guardRegistration 重试与继续必须沿用原任务固定的档位、工程与验收登记及绑定关系；变化则拒绝，不静默改目的地。
func (t *taskService) guardRegistration(taskID string) *uiprotocol.Problem {
	view, err := t.cfg.Runtime.Get(context.Background(), taskID)
	if err != nil {
		return nil
	}
	run := view.LastRun
	if view.ActiveRun != nil {
		run = view.ActiveRun
	}
	if run == nil {
		return nil
	}
	changed := problem(uiprotocol.CodeRegistrationChanged, "任务引用的档位、工程或验收登记已变化，不能按原配置继续。", false)
	profile := t.profiles[run.ProfileRef]
	ws := t.workspaceForRoot(view.SourceRoot)
	if profile == nil || profile.Runtime.Digest != run.ProfileDigest || ws == nil {
		return changed
	}
	runRegistered := strings.TrimSpace(run.RegisteredVerifierDigest)
	if runRegistered == "" {
		runRegistered = strings.TrimSpace(run.VerifierDigest)
	}
	for _, vRef := range t.boundVerifiers[ws.Ref] {
		if v := t.verifiers[vRef]; v != nil && verifierRegisteredDigest(v.Profile) == runRegistered {
			return nil
		}
	}
	return changed
}

func taskInvalid(message string) *uiprotocol.Problem {
	return problem(uiprotocol.CodeInvalidArgument, message, false)
}

func taskUnavailable(message string) *uiprotocol.Problem {
	return problem(uiprotocol.CodeCapabilityUnavailable, message, false)
}

func validTaskCommand(commandID, taskID string) *uiprotocol.Problem {
	switch {
	case !taskCommandPattern.MatchString(commandID):
		return taskInvalid("command_id 必须是 1 到 64 字节的字母、数字、. _ : -，且以字母或数字开头。")
	case !taskIDPattern.MatchString(taskID):
		return taskInvalid("task_id 不合法。")
	}
	return nil
}

func (t *taskService) deadline(seconds int) (time.Duration, *uiprotocol.Problem) {
	if t.cfg.MaxDeadlineSeconds < 0 || int64(t.cfg.MaxDeadlineSeconds) > taskMaxDeadlineSeconds {
		return 0, taskInvalid("后台 deadline_max_seconds 配置非法。")
	}
	if seconds < 0 {
		return 0, taskInvalid("deadline_seconds 不能为负数。")
	}
	if seconds == 0 {
		if t.cfg.DefaultDeadlineSeconds < 0 {
			return 0, taskInvalid("后台默认期限配置非法。")
		}
		if t.cfg.DefaultDeadlineSeconds == 0 {
			return 0, nil
		}
		seconds = t.cfg.DefaultDeadlineSeconds
	}
	if int64(seconds) > taskMaxDeadlineSeconds {
		return 0, taskInvalid("deadline_seconds 超出可表示的时长上限。")
	}
	if t.cfg.MaxDeadlineSeconds > 0 && seconds > t.cfg.MaxDeadlineSeconds {
		return 0, taskInvalid("deadline_seconds 超过后台上限。")
	}
	return time.Duration(seconds) * time.Second, nil
}

func (t *taskService) submit(ctx context.Context, args uiprotocol.TasksSubmitArgs) (uiprotocol.TaskDetailOut, *uiprotocol.Problem) {
	view, _, prob := t.submitWithSpec(ctx, args, nil, nil)
	if prob != nil {
		return uiprotocol.TaskDetailOut{}, prob
	}
	return t.detail(view), nil
}

// taskSubmitOptions 只允许后台内部调用方附加，绝不从 ui.tasks.submit、MCP 或任何 HTTP 入参反序列化。
// verification 是目标断言绑定后的当次档位副本；为空时沿用登记档位，保持原行为。
type taskSubmitOptions struct {
	reviewedGoal        *goalReviewReceipt
	confirmedPlanDigest string
	verification        *runmodel.VerifierProfile
	replayOnly          bool
	beforeSubmit        func() *uiprotocol.Problem
	submitUncertain     func()
}

// verifierRegisteredDigest 返回档位稳定的原登记摘要；旧档位没有单独登记摘要时沿用原 Digest。
func verifierRegisteredDigest(p runmodel.VerifierProfile) string {
	if registered := strings.TrimSpace(p.RegisteredDigest); registered != "" {
		return registered
	}
	return strings.TrimSpace(p.Digest)
}

// validateSelection 校验配置修订、已登记工程、固定验收器、二者绑定关系以及该工程下的只读参考引用。
// 普通入口与 Board 入口、新旧客户端统一走这条后端校验，不允许任何绕过。
func (t *taskService) validateSelection(args uiprotocol.TasksSubmitArgs) (*TaskWorkspace, *TaskVerifier, []string, *uiprotocol.Problem) {
	if expRev := strings.TrimSpace(args.ExpectedConfigRevision); expRev != "" && expRev != t.configRevision {
		return nil, nil, nil, problem(uiprotocol.CodeRegistrationChanged, "受信配置修订已变化，请刷新可选项后重新确认。", false)
	}
	ws := t.workspaces[args.WorkspaceRef]
	if ws == nil {
		return nil, nil, nil, taskInvalid("workspace_ref 未登记。")
	}
	if !t.workspaceAliasCurrent(ws) {
		return nil, nil, nil, problem(uiprotocol.CodeRegistrationChanged, "工程登记路径已变化，请重新加载受信配置。", false)
	}
	ver := t.verifiers[args.VerifierRef]
	if ver == nil {
		return nil, nil, nil, taskInvalid("verifier_ref 未登记。")
	}
	if !t.isBound(ws.Ref, ver.Ref) {
		if len(t.boundWorkspaces[ver.Ref]) == 0 {
			return nil, nil, nil, taskInvalid("verifier_ref 尚未绑定到任何已登记工程，拒绝未绑定执行。")
		}
		return nil, nil, nil, taskInvalid("verifier_ref 未绑定到指定的 workspace_ref，拒绝错配组合。")
	}
	readOnly := t.readOnlyPaths(ws, args.ReadRefs)
	if len(readOnly) != len(args.ReadRefs) {
		return nil, nil, nil, taskInvalid("read_refs 含未在该工程下登记、或重复的引用。")
	}
	return ws, ver, readOnly, nil
}

func (t *taskService) submitWithSpec(ctx context.Context, args uiprotocol.TasksSubmitArgs, codingSOP *runmodel.CodingSOPSpec, budgetPolicy *runmodel.BudgetPolicy) (taskruntime.TaskView, *TaskProfile, *uiprotocol.Problem) {
	return t.submitWithSpecOptions(ctx, args, codingSOP, budgetPolicy, taskSubmitOptions{})
}

func (t *taskService) submitWithSpecOptions(ctx context.Context, args uiprotocol.TasksSubmitArgs, codingSOP *runmodel.CodingSOPSpec, budgetPolicy *runmodel.BudgetPolicy, opts taskSubmitOptions) (taskruntime.TaskView, *TaskProfile, *uiprotocol.Problem) {
	var view taskruntime.TaskView
	if prob := t.require(); prob != nil {
		return view, nil, prob
	}
	if prob := guardInstance(t.instanceID, args.ExpectedBackendInstanceID); prob != nil {
		return view, nil, prob
	}
	goal := strings.TrimSpace(args.Goal)
	switch {
	case !taskCommandPattern.MatchString(args.CommandID):
		return view, nil, taskInvalid("command_id 必须是 1 到 64 字节的字母、数字、. _ : -，且以字母或数字开头。")
	case goal == "":
		return view, nil, taskInvalid("goal 不能为空。")
	case len(goal) > uiprotocol.TaskGoalMaxBytes:
		return view, nil, problem(uiprotocol.CodeBudgetExceeded, "goal 超出长度上限。", false)
	case args.GoalMode == string(runmodel.GoalNativeRequired):
		return view, nil, taskUnavailable("native_required 未提供：没有已验证的原生 Goal 生命周期适配，请改用 host。")
	case args.GoalMode != uiprotocol.TaskGoalHost:
		return view, nil, taskInvalid("goal_mode 只接受 host。")
	}
	p := t.profiles[args.ProfileRef]
	if p == nil {
		return view, nil, taskInvalid("profile_ref 未登记。")
	}
	if !p.Available {
		return view, nil, taskUnavailable(p.UnavailableReason)
	}
	ws, ver, readOnly, prob := t.validateSelection(args)
	if prob != nil {
		return view, nil, prob
	}
	deadline, prob := t.deadline(args.DeadlineSeconds)
	if prob != nil {
		return view, nil, prob
	}
	// 目标断言绑定只能来自后台内部选项，且必须仍对应当前登记档位；绑定副本只进入本次 spec.Verification，
	// 不覆盖全局验收器，也不影响其他任务。
	verificationProfile := ver.Profile
	if opts.verification != nil {
		bound := *opts.verification
		if len(bound.GoalAssertions) > 0 {
			if bound.RegisteredDigest == "" || bound.RegisteredDigest != verifierRegisteredDigest(ver.Profile) {
				return view, nil, problem(uiprotocol.CodeRegistrationChanged, "验收档位登记已变化，不能按原绑定提交目标断言，请刷新后重新确认。", false)
			}
		}
		verificationProfile = bound
	}
	spec := runmodel.TaskSpec{
		Goal:         goal,
		GoalMode:     runmodel.GoalHost,
		Deadline:     deadline,
		Runtime:      p.Runtime,
		Workspace:    runmodel.WorkspaceGrant{Root: ws.Root, ReadOnly: readOnly},
		Verification: verificationProfile,
		CodingSOP:    codingSOP,
		Budget:       budgetPolicy,
	}
	if opts.reviewedGoal != nil {
		receipt := opts.reviewedGoal
		if codingSOP == nil || goalReviewHash(codingSOP.SuiteTarget) != receipt.SuiteDigest ||
			goalReviewHash(reviewedGoalSettings{Budget: budgetPolicy, Deadline: deadline}) != receipt.PolicyDigest {
			return view, nil, problem(uiprotocol.CodePlanMismatch, "实际执行条件与目标确认回执不一致。", false)
		}
		review := receipt.Plan
		review.GoalRevision = codingSOP.GoalRevision
		if err := taskruntime.BindReviewedPlan(&spec, review); err != nil {
			return view, nil, problem(uiprotocol.CodePlanMismatch, "无法将已确认方案绑定到实际任务。", false)
		}
		// The response can be lost after runtime persistence and before the goal link.
		if existing, err := t.cfg.Runtime.ReplaySubmit(ctx, args.CommandID, spec); err == nil {
			return existing, p, nil
		}
		if !review.NoAdditionalDeadline && !time.Now().Before(review.ExpiresAt) {
			return view, nil, problem(uiprotocol.CodeSnapshotExpired, "该次确认已过期，请重新审阅。", false)
		}
	}
	submit := t.cfg.Runtime.Submit
	if opts.replayOnly {
		submit = t.cfg.Runtime.ReplaySubmit
	}
	if opts.beforeSubmit != nil {
		if prob := opts.beforeSubmit(); prob != nil {
			return view, nil, prob
		}
	}
	view, err := submit(ctx, args.CommandID, spec)
	if err != nil {
		if opts.submitUncertain != nil {
			opts.submitUncertain()
		}
		return view, nil, taskProblem(err)
	}
	return view, p, nil
}

// readOnlyPaths 按登记顺序返回选中的只读目录；遇到未登记引用即停止，由调用方按数量判定。
func (t *taskService) readOnlyPaths(ws *TaskWorkspace, refs []string) []string {
	var out []string
	for _, r := range ws.ReadOnly {
		if slices.Contains(refs, r.Ref) {
			out = append(out, r.Path)
		}
	}
	return out
}

func (t *taskService) list(ctx context.Context, args uiprotocol.TasksListArgs) (uiprotocol.TasksListOut, *uiprotocol.Problem) {
	out := uiprotocol.TasksListOut{Tasks: []uiprotocol.TaskSummaryOut{}}
	if prob := t.require(); prob != nil {
		return out, prob
	}
	if args.WorkspaceRef != "" || args.CompletedAfter != "" || args.CompletedThrough != "" {
		return t.listCompletions(out, args)
	}
	limit := args.Limit
	if limit == 0 {
		limit = taskDefaultPage
	}
	query := strings.ToLower(strings.TrimSpace(args.Query))
	offset := 0
	var cursorErr error
	if args.Cursor != "" {
		offset, cursorErr = strconv.Atoi(args.Cursor)
	}
	switch {
	case limit < 1 || limit > taskMaxPage:
		return out, taskInvalid("limit 必须在 1 到 200 之间。")
	case len(query) > uiprotocol.TaskQueryMaxLen:
		return out, taskInvalid("query 过长。")
	case cursorErr != nil || offset < 0:
		return out, taskInvalid("cursor 不合法。")
	}
	summaries, err := t.cfg.Runtime.List(ctx, taskMaxEventPage)
	if err != nil {
		return out, taskProblem(err)
	}
	matched := make([]string, 0, len(summaries))
	for _, item := range summaries {
		if query == "" || strings.Contains(strings.ToLower(item.ID), query) || strings.Contains(strings.ToLower(item.Goal), query) {
			matched = append(matched, item.ID)
		}
	}
	if offset > len(matched) {
		offset = len(matched)
	}
	for _, id := range matched[offset:] {
		if len(out.Tasks) == limit {
			break
		}
		view, err := t.cfg.Runtime.Get(ctx, id)
		if err != nil {
			return out, taskProblem(err)
		}
		item := uiprotocol.TaskSummaryOut{TaskID: view.ID, Revision: view.Revision, Stage: string(view.Stage),
			Goal: view.Goal, Attempts: view.Attempts, UpdatedAt: stamp(view.UpdatedAt)}
		if view.ActiveRun != nil {
			item.ProfileRef = view.ActiveRun.ProfileRef
		} else if view.LastRun != nil {
			item.ProfileRef = view.LastRun.ProfileRef
		}
		out.Tasks = append(out.Tasks, item)
	}
	if offset+limit < len(matched) {
		out.HasMore = true
		out.NextCursor = strconv.Itoa(offset + limit)
	}
	return out, nil
}

// loadTask 校验 task_id 并读取任务视图，失败时返回稳定错误码。
func (t *taskService) loadTask(ctx context.Context, taskID string) (taskruntime.TaskView, *uiprotocol.Problem) {
	if !taskIDPattern.MatchString(taskID) {
		return taskruntime.TaskView{}, taskInvalid("task_id 不合法。")
	}
	view, err := t.cfg.Runtime.Get(ctx, taskID)
	if err != nil {
		return taskruntime.TaskView{}, taskProblem(err)
	}
	return view, nil
}

// projectTask 把运行时操作的结果投影为任务详情。
func (t *taskService) projectTask(run func() (taskruntime.TaskView, error)) (uiprotocol.TaskDetailOut, *uiprotocol.Problem) {
	view, err := run()
	if err != nil {
		return uiprotocol.TaskDetailOut{}, taskProblem(err)
	}
	return t.detail(view), nil
}

func (t *taskService) events(ctx context.Context, args uiprotocol.TasksEventsArgs) (uiprotocol.TasksEventsOut, *uiprotocol.Problem) {
	out := uiprotocol.TasksEventsOut{Events: []uiprotocol.TaskEventOut{}}
	if prob := t.require(); prob != nil {
		return out, prob
	}
	limit := args.Limit
	if limit == 0 {
		limit = 200
	}
	switch {
	case !taskIDPattern.MatchString(args.TaskID):
		return out, taskInvalid("task_id 不合法。")
	case limit < 1 || limit > taskMaxEventPage:
		return out, taskInvalid("limit 必须在 1 到 500 之间。")
	}
	page, err := t.cfg.Runtime.Events(ctx, args.TaskID, args.AfterSeq, limit)
	if err != nil {
		return out, taskProblem(err)
	}
	view, err := t.cfg.Runtime.Get(ctx, args.TaskID)
	if err != nil {
		return out, taskProblem(err)
	}
	out.TaskID, out.NextSeq, out.HasMore = args.TaskID, page.NextSeq, page.HasMore
	out.ArchivedEvents, out.ArchivedBeforeSeq = page.ArchivedEvents, page.ArchivedBeforeSeq
	out.Revision, out.Stage = view.Revision, string(view.Stage)
	usedBytes := 0
	for i, e := range page.Events {
		item := uiprotocol.TaskEventOut{Seq: e.Seq, Run: string(e.Run), Epoch: e.Epoch, Kind: e.Kind,
			Text: e.Text, At: stamp(e.At), Command: string(e.Command), Tool: projectTaskTool(e.Tool)}
		if e.Dispatch != nil {
			item.Dispatch = &uiprotocol.TaskDispatchReceiptOut{ID: string(e.Dispatch.ID), Status: string(e.Dispatch.Status)}
		}
		encoded, err := json.Marshal(item)
		if err != nil {
			return out, problem(uiprotocol.CodeInternal, "事件序列化失败。", false)
		}
		if len(out.Events) > 0 && usedBytes+len(encoded)+1 > MaxPageBytes {
			out.HasMore = true
			out.NextSeq = out.Events[len(out.Events)-1].Seq
			break
		}
		usedBytes += len(encoded) + 1
		out.Events = append(out.Events, item)
		if i == len(page.Events)-1 {
			out.NextSeq = item.Seq
		}
	}
	return out, nil
}

func projectTaskTool(tool *runmodel.ToolReceipt) *uiprotocol.TaskToolReceiptOut {
	if tool == nil {
		return nil
	}
	return &uiprotocol.TaskToolReceiptOut{Dispatch: string(tool.Dispatch), Call: string(tool.Call),
		Session: tool.Session, Status: string(tool.Status)}
}

func (t *taskService) respondView(ctx context.Context, args uiprotocol.TasksRespondArgs) (taskruntime.TaskView, *uiprotocol.Problem) {
	if prob := t.require(); prob != nil {
		return taskruntime.TaskView{}, prob
	}
	if prob := t.validateRespond(args); prob != nil {
		return taskruntime.TaskView{}, prob
	}
	decision := runmodel.PermissionDecision{
		Run: runmodel.RunID(args.Run), GrantEpoch: args.GrantEpoch, Command: runmodel.CommandID(args.PermissionRef),
		Allow: args.OptionID == uiprotocol.TaskPermissionAllowOnce,
	}
	view, err := t.cfg.Runtime.Respond(ctx, args.CommandID, args.TaskID, args.ExpectedRevision, decision)
	if err != nil {
		return taskruntime.TaskView{}, taskProblem(err)
	}
	return view, nil
}

// validateRespond 校验审批答复的输入。拒绝权限是收缩操作，不因后台重启而被禁止；允许必须来自当前实例的确认。
func (t *taskService) validateRespond(args uiprotocol.TasksRespondArgs) *uiprotocol.Problem {
	if prob := validTaskCommand(args.CommandID, args.TaskID); prob != nil {
		return prob
	}
	switch {
	case args.Run == "" || args.PermissionRef == "":
		return taskInvalid("run 与 permission_ref 必填。")
	case taskBudgetAlertIDPattern.MatchString(args.PermissionRef):
		return problem(uiprotocol.CodeInvalidState, "不能借用业务 Permission 审批入口处理预算告警，请改用 ui.task_budget.resolve。", false)
	case args.OptionID != uiprotocol.TaskPermissionAllowOnce && args.OptionID != uiprotocol.TaskPermissionReject:
		return taskInvalid("option_id 只接受 allow_once 或 reject。")
	}
	if args.OptionID != uiprotocol.TaskPermissionReject {
		return guardInstance(t.instanceID, args.ExpectedBackendInstanceID)
	}
	return nil
}

// taskRuntimeCommand 是控制命令在任务运行时上的统一调用形式。
type taskRuntimeCommand func(*taskruntime.Runtime, context.Context, string, string, uint64) (taskruntime.TaskView, error)

// taskCommandInput 归拢控制命令共用的校验字段。
type taskCommandInput struct {
	commandID          string
	taskID             string
	revision           uint64
	expectedInstanceID string
}

// taskCommandOpts 区分控制命令的校验差异：取消不因后台重启被禁止，重试与继续须沿用原任务的登记并核验目标板状态。
type taskCommandOpts struct {
	instanceExempt      bool
	checkRegistration   bool
	checkBoundGoal      bool
	forbidBoundGoalEdit bool
	emptyTextMsg        string
}

type taskCommandCall struct {
	in   taskCommandInput
	text string
	opts taskCommandOpts
	run  taskRuntimeCommand
}

// goalEdit 让携带目标文本的运行时方法符合统一的命令调用形式。
func goalEdit(run func(*taskruntime.Runtime, context.Context, string, string, uint64, string) (taskruntime.TaskView, error), text string) taskRuntimeCommand {
	return func(rt *taskruntime.Runtime, ctx context.Context, commandID, taskID string, revision uint64) (taskruntime.TaskView, error) {
		return run(rt, ctx, commandID, taskID, revision, text)
	}
}

// runTaskCommandView 依次完成实例核对、输入校验与登记复核，通过后进入任务运行时并返回任务视图。
func (t *taskService) runTaskCommandView(ctx context.Context, in taskCommandInput, text string, opts taskCommandOpts, run taskRuntimeCommand) (taskruntime.TaskView, *uiprotocol.Problem) {
	if prob := t.require(); prob != nil {
		return taskruntime.TaskView{}, prob
	}
	if !opts.instanceExempt {
		if prob := guardInstance(t.instanceID, in.expectedInstanceID); prob != nil {
			return taskruntime.TaskView{}, prob
		}
	}
	if prob := validTaskCommand(in.commandID, in.taskID); prob != nil {
		return taskruntime.TaskView{}, prob
	}
	if opts.emptyTextMsg != "" && text == "" {
		return taskruntime.TaskView{}, taskInvalid(opts.emptyTextMsg)
	}
	if text != "" && len(text) > uiprotocol.TaskGoalMaxBytes {
		return taskruntime.TaskView{}, problem(uiprotocol.CodeBudgetExceeded, "目标文本超出长度上限。", false)
	}
	if opts.checkRegistration {
		if prob := t.guardRegistration(in.taskID); prob != nil {
			return taskruntime.TaskView{}, prob
		}
	}
	view, err := run(t.cfg.Runtime, ctx, in.commandID, in.taskID, in.revision)
	if err != nil {
		return taskruntime.TaskView{}, taskProblem(err)
	}
	return view, nil
}

func (t *taskService) reconcileView(ctx context.Context, taskID string) (taskruntime.TaskView, *uiprotocol.Problem) {
	if prob := t.require(); prob != nil {
		return taskruntime.TaskView{}, prob
	}
	if !taskIDPattern.MatchString(taskID) {
		return taskruntime.TaskView{}, taskInvalid("task_id 不合法。")
	}
	view, err := t.cfg.Runtime.Reconcile(ctx, taskID)
	if err != nil {
		return taskruntime.TaskView{}, taskProblem(err)
	}
	return view, nil
}

// artifactReadPurpose is internal. Request fields never select governance access.
type artifactReadPurpose uint8

const (
	artifactReadTask artifactReadPurpose = iota
	artifactReadOptimizationReport
)

type resolvedArtifactTarget struct {
	binding    verification.ArtifactBinding
	snapshot   string
	currentRun bool
	codingTask bool
}

func currentTaskRun(v taskruntime.TaskView) *taskruntime.RunView {
	if v.ActiveRun != nil {
		return v.ActiveRun
	}
	return v.LastRun
}

// taskActivityStageActive 报告阶段是否仍在执行：终态、等待用户、暂停与对账都不算。
// 这些阶段不下发 latest_activity，避免把已结束运行的事件冒充当前进展。
func taskActivityStageActive(stage taskruntime.Stage) bool {
	switch stage {
	case taskruntime.StageStarting, taskruntime.StageRunning, taskruntime.StageFreezing, taskruntime.StageVerifying:
		return true
	}
	return false
}

// activeTaskRun 只返回仍在执行的活跃运行，专供“最近可见活动”投影使用；
// 绝不回退 LastRun，与 currentTaskRun（允许回退 LastRun 读取历史产物证据）语义相互独立。
func activeTaskRun(v taskruntime.TaskView) *taskruntime.RunView {
	if v.ActiveRun == nil || !taskActivityStageActive(v.Stage) {
		return nil
	}
	return v.ActiveRun
}

func hasArtifactExpectations(args uiprotocol.ArtifactsGetArgs) bool {
	return strings.TrimSpace(args.ExpectedRun) != "" ||
		strings.TrimSpace(args.ExpectedCandidateID) != "" ||
		strings.TrimSpace(args.ExpectedPatchDigest) != "" ||
		strings.TrimSpace(args.ExpectedVerifierDigest) != ""
}

func resolveArtifactTarget(view taskruntime.TaskView, args uiprotocol.ArtifactsGetArgs) (resolvedArtifactTarget, *uiprotocol.Problem) {
	return resolveArtifactTargetFor(view, args, artifactReadTask)
}

func resolveArtifactTargetFor(view taskruntime.TaskView, args uiprotocol.ArtifactsGetArgs, purpose artifactReadPurpose) (resolvedArtifactTarget, *uiprotocol.Problem) {
	kind, candID, ok := verification.ParseArtifactRef(args.Ref)
	if !ok {
		return resolvedArtifactTarget{}, problem(uiprotocol.CodeNotFound, "产物不存在或引用不合法。", false)
	}
	expRun := strings.TrimSpace(args.ExpectedRun)
	expCand := strings.TrimSpace(args.ExpectedCandidateID)
	expPatch := strings.TrimSpace(args.ExpectedPatchDigest)
	expVer := strings.TrimSpace(args.ExpectedVerifierDigest)
	if purpose == artifactReadOptimizationReport && (kind != "report" || expRun == "" || expCand == "" || expPatch == "" || expVer == "") {
		return resolvedArtifactTarget{}, problem(uiprotocol.CodeEvidenceUnavailable, "改进对照需要绑定完整的独立验收报告。", false)
	}
	if expRun != "" && !taskRunIDPattern.MatchString(expRun) {
		return resolvedArtifactTarget{}, taskInvalid("expected_run 不合法。")
	}
	if expCand != "" && !taskCandIDPattern.MatchString(expCand) {
		return resolvedArtifactTarget{}, taskInvalid("expected_candidate_id 不合法。")
	}

	curRun := currentTaskRun(view)
	codingTask := view.IsCodingSOP || view.CodingSOP != nil

	// 历史读取必须明确指定运行号，再按调用用途核对该回执。
	if expRun != "" && (curRun == nil || expRun != string(curRun.Run)) {
		return resolveHistoricalArtifactTarget(view, args.Ref, kind, candID, expRun, expCand, expPatch, expVer, codingTask, purpose)
	}

	if curRun == nil || view.Candidate == nil {
		return resolvedArtifactTarget{}, problem(uiprotocol.CodeEvidenceUnavailable, "任务当前运行尚无已冻结候选产物，拒绝读取未绑定或历史产物。", false)
	}
	cand := view.Candidate
	if cand.Task != runmodel.TaskID(view.ID) || cand.Run != curRun.Run {
		return resolvedArtifactTarget{}, problem(uiprotocol.CodeEvidenceUnavailable, "冻结候选与当前运行绑定不一致，已拒绝读取。", false)
	}
	if cand.ID != candID {
		return resolvedArtifactTarget{}, problem(uiprotocol.CodeEvidenceUnavailable, "产物引用与任务当前运行的冻结候选不符，拒绝读取旧运行或伪造产物。", false)
	}

	var verifierDigest string
	if kind == "report" {
		if view.Verification == nil || view.Verification.Report != args.Ref ||
			view.Verification.Candidate != cand.ID || view.Verification.Run != cand.Run {
			return resolvedArtifactTarget{}, problem(uiprotocol.CodeEvidenceUnavailable, "验收报告引用与任务当前运行或冻结候选不符，已拒绝读取。", false)
		}
		if curRun.VerifierDigest != "" && view.Verification.VerifierDigest != "" && curRun.VerifierDigest != view.Verification.VerifierDigest {
			return resolvedArtifactTarget{}, problem(uiprotocol.CodeEvidenceUnavailable, "验收报告摘要与当前运行登记的验收器不符，已拒绝读取。", false)
		}
		verifierDigest = strings.TrimSpace(view.Verification.VerifierDigest)
		if verifierDigest == "" {
			verifierDigest = strings.TrimSpace(curRun.VerifierDigest)
		}
	} else if view.Verification != nil && view.Verification.Candidate == cand.ID && view.Verification.Run == cand.Run {
		verifierDigest = strings.TrimSpace(view.Verification.VerifierDigest)
	}

	snapshot := ""
	if codingTask {
		if !verification.IsSHA256Hex(cand.PatchDigest) || strings.TrimSpace(cand.BaselineDigest) == "" || strings.TrimSpace(cand.TreeDigest) == "" {
			return resolvedArtifactTarget{}, problem(uiprotocol.CodeEvidenceUnavailable, "编程候选缺少完整基线或补丁摘要绑定，已拒绝读取。", false)
		}
		if view.CodingSOP != nil {
			if p := strings.TrimSpace(view.CodingSOP.PatchDigest); p != "" && p != cand.PatchDigest {
				return resolvedArtifactTarget{}, problem(uiprotocol.CodeEvidenceUnavailable, "编程流程记录的补丁摘要与冻结候选不一致，已拒绝读取。", false)
			}
			for _, chk := range view.CodingSOP.Checks {
				if chk != nil && strings.TrimSpace(chk.PatchDigest) != "" && strings.TrimSpace(chk.PatchDigest) != cand.PatchDigest {
					return resolvedArtifactTarget{}, problem(uiprotocol.CodeEvidenceUnavailable, "独立检查记录的补丁摘要与冻结候选不一致，已拒绝读取。", false)
				}
			}
			snapshot = strings.TrimSpace(view.CodingSOP.SnapshotDigest)
		}
	}

	if expCand != "" && expCand != string(cand.ID) {
		return resolvedArtifactTarget{}, problem(uiprotocol.CodeRevisionMismatch, "产物候选与期望绑定不符，请刷新任务详情后重试。", false)
	}
	if expPatch != "" && expPatch != cand.PatchDigest {
		return resolvedArtifactTarget{}, problem(uiprotocol.CodeRevisionMismatch, "产物补丁摘要与期望绑定不符，请刷新任务详情后重试。", false)
	}
	if expVer != "" && expVer != verifierDigest {
		return resolvedArtifactTarget{}, problem(uiprotocol.CodeRevisionMismatch, "产物验收器摘要与期望绑定不符，请刷新任务详情后重试。", false)
	}

	return resolvedArtifactTarget{
		binding: verification.ArtifactBinding{
			TaskID:         view.ID,
			Ref:            args.Ref,
			Kind:           kind,
			CandidateID:    cand.ID,
			Run:            cand.Run,
			Baseline:       cand.Baseline,
			BaselineDigest: cand.BaselineDigest,
			TreeDigest:     cand.TreeDigest,
			PatchDigest:    cand.PatchDigest,
			VerifierDigest: verifierDigest,
		},
		snapshot:   snapshot,
		currentRun: true,
		codingTask: codingTask,
	}, nil
}

func resolveHistoricalArtifactTarget(
	view taskruntime.TaskView,
	ref, kind string,
	candID runmodel.ArtifactID,
	expRun, expCand, expPatch, expVer string,
	codingTask bool,
	purpose artifactReadPurpose,
) (resolvedArtifactTarget, *uiprotocol.Problem) {
	if view.Steer == nil {
		return resolvedArtifactTarget{}, problem(uiprotocol.CodeRevisionMismatch, "产物对应的运行与任务当前运行不符，拒绝错绑旧运行产物。", false)
	}
	var matched *taskruntime.PriorRunEvidence
	for i := range view.Steer.PriorEvidence {
		ev := &view.Steer.PriorEvidence[i]
		if ev.IsCodingRetry() != (purpose == artifactReadOptimizationReport) {
			continue
		}
		if ev.IsCodingRetry() && ev.GrantEpoch != view.GrantEpoch {
			continue
		}
		if string(ev.Run) == expRun && ev.Candidate != nil && ev.Candidate.Run == ev.Run && ev.Candidate.Task == runmodel.TaskID(view.ID) {
			matched = ev
			break
		}
	}
	if matched == nil {
		return resolvedArtifactTarget{}, problem(uiprotocol.CodeRevisionMismatch, "产物对应的运行与任务当前运行不符，拒绝错绑旧运行产物。", false)
	}
	cand := matched.Candidate
	if cand.ID != candID {
		return resolvedArtifactTarget{}, problem(uiprotocol.CodeEvidenceUnavailable, "产物引用与指定历史运行的冻结候选不符，已拒绝读取。", false)
	}
	var verifierDigest string
	if kind == "report" {
		if matched.Verification == nil || matched.Verification.Report != ref ||
			matched.Verification.Candidate != cand.ID || matched.Verification.Run != cand.Run {
			return resolvedArtifactTarget{}, problem(uiprotocol.CodeEvidenceUnavailable, "历史验收报告引用与指定运行或候选不符，已拒绝读取。", false)
		}
		verifierDigest = strings.TrimSpace(matched.Verification.VerifierDigest)
	} else if matched.Verification != nil && matched.Verification.Candidate == cand.ID && matched.Verification.Run == cand.Run {
		verifierDigest = strings.TrimSpace(matched.Verification.VerifierDigest)
	}
	if codingTask {
		if !verification.IsSHA256Hex(cand.PatchDigest) || strings.TrimSpace(cand.BaselineDigest) == "" || strings.TrimSpace(cand.TreeDigest) == "" {
			return resolvedArtifactTarget{}, problem(uiprotocol.CodeEvidenceUnavailable, "历史编程候选缺少完整摘要绑定，已拒绝读取。", false)
		}
		if p := strings.TrimSpace(matched.PatchDigest); p != "" && p != cand.PatchDigest {
			return resolvedArtifactTarget{}, problem(uiprotocol.CodeEvidenceUnavailable, "历史运行补丁摘要与冻结候选不一致，已拒绝读取。", false)
		}
	}
	if expCand != "" && expCand != string(cand.ID) {
		return resolvedArtifactTarget{}, problem(uiprotocol.CodeRevisionMismatch, "产物候选与期望绑定不符，请刷新任务详情后重试。", false)
	}
	if expPatch != "" && expPatch != cand.PatchDigest {
		return resolvedArtifactTarget{}, problem(uiprotocol.CodeRevisionMismatch, "产物补丁摘要与期望绑定不符，请刷新任务详情后重试。", false)
	}
	if expVer != "" && expVer != verifierDigest {
		return resolvedArtifactTarget{}, problem(uiprotocol.CodeRevisionMismatch, "产物验收器摘要与期望绑定不符，请刷新任务详情后重试。", false)
	}
	return resolvedArtifactTarget{
		binding: verification.ArtifactBinding{
			TaskID:         view.ID,
			Ref:            ref,
			Kind:           kind,
			CandidateID:    cand.ID,
			Run:            cand.Run,
			Baseline:       cand.Baseline,
			BaselineDigest: cand.BaselineDigest,
			TreeDigest:     cand.TreeDigest,
			PatchDigest:    cand.PatchDigest,
			VerifierDigest: verifierDigest,
		},
		snapshot:   strings.TrimSpace(matched.SnapshotDigest),
		currentRun: false,
		codingTask: codingTask,
	}, nil
}

const maxFallbackArtifactBytes = 64 << 20

// readAndVerifyFallbackArtifact 在自定义 ArtifactReader 未实现 BoundArtifactReader 时，
// 仍按全量字节流核对补丁摘要或报告绑定后返回请求偏移处的一页。
func readAndVerifyFallbackArtifact(
	ctx context.Context,
	reader verification.ArtifactReader,
	binding verification.ArtifactBinding,
	offset uint64,
) (verification.VerifiedArtifactPage, error) {
	var (
		all    bytes.Buffer
		cursor uint64
	)
	for {
		if err := ctx.Err(); err != nil {
			return verification.VerifiedArtifactPage{}, err
		}
		page, err := reader.ReadArtifact(ctx, binding.TaskID, binding.Ref, cursor)
		if err != nil {
			return verification.VerifiedArtifactPage{}, err
		}
		if all.Len()+len(page.Data) > maxFallbackArtifactBytes {
			return verification.VerifiedArtifactPage{}, fmt.Errorf("%w: artifact exceeds size limit", verification.ErrTampered)
		}
		all.Write(page.Data)
		if page.EOF {
			break
		}
		if page.Next <= cursor {
			return verification.VerifiedArtifactPage{}, fmt.Errorf("%w: non-advancing artifact pagination", verification.ErrTampered)
		}
		cursor = page.Next
	}
	raw := all.Bytes()
	var (
		verdict       runmodel.Verdict
		contentDigest string
		err           error
	)
	if binding.Kind == "patch" {
		contentDigest, err = verification.VerifyPatchContent(raw, binding)
	} else {
		verdict, contentDigest, err = verification.VerifyReportContent(raw, binding)
	}
	if err != nil {
		return verification.VerifiedArtifactPage{}, err
	}
	total := uint64(len(raw))
	var page verification.ArtifactPage
	if binding.UTF8Text {
		pageSize := verification.ArtifactPageSize
		if binding.MaxBytes > 0 && binding.MaxBytes < pageSize {
			pageSize = binding.MaxBytes
		}
		chunk, next, eof, serr := verification.SliceUTF8Page(raw, offset, pageSize)
		if serr != nil {
			return verification.VerifiedArtifactPage{}, serr
		}
		page = verification.ArtifactPage{Data: chunk, Next: next, EOF: eof}
	} else if offset >= total {
		page = verification.ArtifactPage{Data: []byte{}, Next: offset, EOF: true}
	} else {
		end := offset + verification.ArtifactPageSize
		if end > total || end < offset {
			end = total
		}
		chunk := make([]byte, end-offset)
		copy(chunk, raw[offset:end])
		page = verification.ArtifactPage{Data: chunk, Next: end, EOF: end >= total}
	}
	return verification.VerifiedArtifactPage{
		Page:           page,
		Kind:           binding.Kind,
		CandidateID:    binding.CandidateID,
		Run:            binding.Run,
		Baseline:       binding.Baseline,
		BaselineDigest: binding.BaselineDigest,
		TreeDigest:     binding.TreeDigest,
		PatchDigest:    binding.PatchDigest,
		VerifierDigest: binding.VerifierDigest,
		ContentDigest:  contentDigest,
		ReportVerdict:  verdict,
		TotalBytes:     total,
	}, nil
}

func checkMockReportNoConflict(raw []byte, binding verification.ArtifactBinding) error {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return nil
	}
	var obj map[string]any
	if err := json.Unmarshal(trimmed, &obj); err != nil {
		return verification.ErrTampered
	}
	checkStr := func(key, want string) error {
		if want == "" {
			return nil
		}
		v, ok := obj[key]
		if !ok || v == nil {
			return nil
		}
		s, ok := v.(string)
		if !ok || strings.TrimSpace(s) != want {
			return verification.ErrTampered
		}
		return nil
	}
	for _, pair := range [][2]string{
		{"task", binding.TaskID},
		{"task_id", binding.TaskID},
		{"candidate", string(binding.CandidateID)},
		{"run", string(binding.Run)},
		{"patch_digest", binding.PatchDigest},
		{"verifier_digest", binding.VerifierDigest},
	} {
		if err := checkStr(pair[0], pair[1]); err != nil {
			return err
		}
	}
	return nil
}

func (t *taskService) artifact(ctx context.Context, args uiprotocol.ArtifactsGetArgs) (uiprotocol.ArtifactsGetOut, *uiprotocol.Problem) {
	out := uiprotocol.ArtifactsGetOut{TaskID: args.TaskID, Ref: args.Ref}
	if prob := t.require(); prob != nil {
		return out, prob
	}
	if t.cfg.Artifacts == nil {
		return out, taskUnavailable("后台没有产物存储。")
	}
	if !taskIDPattern.MatchString(args.TaskID) {
		return out, taskInvalid("task_id 不合法。")
	}
	if responseViewOf(ctx) == viewLegacy && hasArtifactExpectations(args) {
		return out, taskInvalid("产物绑定预期字段需要 " + uiprotocol.UIRevisionHeader + ": " + uiprotocol.UIRevisionCurrent + "。")
	}
	// 先校验引用语法，保证非法路径引用稳定返回 NotFound。
	if _, _, ok := verification.ParseArtifactRef(args.Ref); !ok {
		return out, problem(uiprotocol.CodeNotFound, "产物不存在或引用不合法。", false)
	}
	view, err := t.cfg.Runtime.Get(ctx, args.TaskID)
	if err != nil {
		return out, taskProblem(err)
	}
	target, prob := resolveArtifactTarget(view, args)
	if prob != nil {
		return out, prob
	}

	target.binding.UTF8Text = true
	var verified verification.VerifiedArtifactPage
	if br, ok := t.cfg.Artifacts.(verification.BoundArtifactReader); ok {
		vp, err := br.ReadBoundArtifact(ctx, target.binding, args.Offset)
		if err != nil {
			return out, artifactReadProblem(ctx, err)
		}
		verified = vp
	} else if target.codingTask || verification.IsSHA256Hex(target.binding.PatchDigest) {
		vp, err := readAndVerifyFallbackArtifact(ctx, t.cfg.Artifacts, target.binding, args.Offset)
		if err != nil {
			return out, artifactReadProblem(ctx, err)
		}
		verified = vp
	} else {
		page, err := t.cfg.Artifacts.ReadArtifact(ctx, args.TaskID, args.Ref, args.Offset)
		if err != nil {
			return out, artifactReadProblem(ctx, err)
		}
		if target.binding.Kind == "report" && args.Offset == 0 && page.EOF {
			if err := checkMockReportNoConflict(page.Data, target.binding); err != nil {
				return out, problem(uiprotocol.CodeEvidenceUnavailable, "产物内容与可信任务绑定不符，已拒绝读取。", false)
			}
		}
		verified = verification.VerifiedArtifactPage{
			Page:           page,
			Kind:           target.binding.Kind,
			CandidateID:    target.binding.CandidateID,
			Run:            target.binding.Run,
			Baseline:       target.binding.Baseline,
			BaselineDigest: target.binding.BaselineDigest,
			TreeDigest:     target.binding.TreeDigest,
			PatchDigest:    target.binding.PatchDigest,
			VerifierDigest: target.binding.VerifierDigest,
		}
	}

	if !verification.IsValidUTF8Text(verified.Page.Data) {
		return out, artifactReadProblem(ctx, verification.ErrNonUTF8Content)
	}
	if !verified.Page.EOF && verified.Page.Next <= args.Offset {
		return out, artifactReadProblem(ctx, verification.ErrTampered)
	}
	out.Data = string(verified.Page.Data)
	out.NextOffset = verified.Page.Next
	out.EOF = verified.Page.EOF

	if responseViewOf(ctx) != viewLegacy {
		out.Kind = verified.Kind
		out.Run = string(verified.Run)
		out.CandidateID = string(verified.CandidateID)
		out.BaselineDigest = verified.BaselineDigest
		out.TreeDigest = verified.TreeDigest
		out.PatchDigest = verified.PatchDigest
		out.VerifierDigest = verified.VerifierDigest
		out.SnapshotDigest = target.snapshot
		out.Binding = &uiprotocol.ArtifactBindingOut{
			TaskID:         view.ID,
			Ref:            args.Ref,
			Kind:           verified.Kind,
			Run:            string(verified.Run),
			CandidateID:    string(verified.CandidateID),
			Baseline:       string(verified.Baseline),
			BaselineDigest: verified.BaselineDigest,
			TreeDigest:     verified.TreeDigest,
			PatchDigest:    verified.PatchDigest,
			VerifierDigest: verified.VerifierDigest,
			SnapshotDigest: target.snapshot,
			ContentDigest:  verified.ContentDigest,
			ReportVerdict:  string(verified.ReportVerdict),
			CurrentRun:     target.currentRun,
			Verified:       true,
		}
	}
	return out, nil
}

func artifactReadProblem(ctx context.Context, err error) *uiprotocol.Problem {
	if ctx.Err() != nil {
		return mapError(ctx, err, "产物读取已取消或超时。")
	}
	switch {
	case errors.Is(err, verification.ErrTampered):
		return problem(uiprotocol.CodeEvidenceUnavailable, "产物实际内容与任务运行或补丁摘要绑定不符，已拒绝读取。", false)
	case errors.Is(err, verification.ErrUTF8OffsetMisaligned):
		return taskInvalid("读取偏移位于多字节 UTF-8 字符内部，请使用合法字符边界偏移。")
	case errors.Is(err, verification.ErrUTF8WindowTooSmall):
		return taskInvalid("单页字节窗口小于当前 UTF-8 字符长度，无法无损切分。")
	case errors.Is(err, verification.ErrNonUTF8Content):
		return problem(uiprotocol.CodeInvalidState, "产物内容为二进制或包含非法 UTF-8 字节，文本产物接口已拒绝返回。", false)
	case errors.Is(err, fs.ErrNotExist), errors.Is(err, verification.ErrInvalid):
		return problem(uiprotocol.CodeNotFound, "产物不存在或引用不合法。", false)
	default:
		return problem(uiprotocol.CodeEvidenceUnavailable, "产物无法通过绑定核验。", false)
	}
}

func (s *Service) taskCapabilities() uiprotocol.TasksCapabilities {
	return s.tasks.capabilities()
}

func (t *taskService) detail(v taskruntime.TaskView) uiprotocol.TaskDetailOut {
	out := uiprotocol.TaskDetailOut{
		TaskID: v.ID, Revision: v.Revision, Stage: string(v.Stage), Goal: v.Goal, GoalMode: string(v.GoalMode),
		GrantEpoch: v.GrantEpoch, Attempts: v.Attempts, WorkspaceLabel: "未登记的工程",
		Runs: []uiprotocol.TaskRunOut{}, Pending: []uiprotocol.TaskPermissionOut{}, Artifacts: []uiprotocol.TaskArtifactOut{},
		CreatedAt: stamp(v.CreatedAt), UpdatedAt: stamp(v.UpdatedAt), Capabilities: t.caps,
	}
	ws := t.workspaceForRoot(v.SourceRoot)
	if ws != nil {
		out.WorkspaceRef, out.WorkspaceLabel = ws.Ref, t.workspaceDisplayLabel(ws)
	}
	var runs []*taskruntime.RunView
	if v.ActiveRun != nil {
		runs = append(runs, v.ActiveRun)
	}
	if v.LastRun != nil && (v.ActiveRun == nil || v.LastRun.Run != v.ActiveRun.Run) {
		runs = append(runs, v.LastRun)
	}
	wsRoot := ""
	if ws != nil {
		wsRoot = ws.Root
	}
	outRegistered := ""
	for i, r := range runs {
		runSubs, runSubSum := projectRunSubagents(r.Subagents, v.Stage, v.SourceRoot, wsRoot)
		out.Runs = append(out.Runs, uiprotocol.TaskRunOut{
			Run: string(r.Run), Attempt: r.Attempt, GrantEpoch: r.GrantEpoch, Command: string(r.Command),
			Dispatch: string(r.Dispatch), DispatchStatus: string(r.DispatchStatus),
			Container: r.Container, Session: r.Session, ProfileRef: r.ProfileRef, ProfileDigest: r.ProfileDigest,
			VerifierDigest: r.VerifierDigest, Baseline: string(r.Baseline), Prepared: r.Prepared,
			FromCheckpoint: string(r.FromCheckpoint), StartedAt: stamp(r.StartedAt),
			Subagents: runSubs, SubagentSummary: runSubSum,
			RetryExperience: projectRetryExperience(r.RetryExperience),
			CodingPrompts: uiprotocol.TaskCodingPromptsOut{
				Plan: uiprotocol.TaskPromptRevisionOut{
					Version: r.CodingPrompts.Plan.Version,
					SHA256:  r.CodingPrompts.Plan.SHA256,
				},
				Execute: uiprotocol.TaskPromptRevisionOut{
					Version: r.CodingPrompts.Execute.Version,
					SHA256:  r.CodingPrompts.Execute.SHA256,
				},
			},
		})
		if i == 0 {
			out.Runs[i].PriorDelegationsReported = priorDelegationsReported(v)
			out.Subagents = append([]uiprotocol.TaskSubagentOut(nil), runSubs...)
			out.SubagentSummary = cloneTaskSubagentSummary(runSubSum)
			if p := t.profiles[r.ProfileRef]; p != nil {
				out.ProfileRef, out.Model = p.Ref, p.Model
			} else {
				out.ProfileRef = r.ProfileRef
			}
			out.ProfileDigest, out.VerifierDigest = r.ProfileDigest, r.VerifierDigest
			outRegistered = strings.TrimSpace(r.RegisteredVerifierDigest)
		}
	}
	if ws != nil && out.VerifierDigest != "" {
		registered := outRegistered
		if registered == "" {
			registered = out.VerifierDigest
		}
		for _, vRef := range t.boundVerifiers[ws.Ref] {
			if ver := t.verifiers[vRef]; ver != nil && verifierRegisteredDigest(ver.Profile) == registered {
				out.VerifierRef = vRef
				break
			}
		}
	}
	for _, p := range v.Pending {
		if p.Decision != nil || p.Reason != "" {
			continue
		}
		out.Pending = append(out.Pending, uiprotocol.TaskPermissionOut{
			PermissionRef: p.Ref, Run: string(p.Run), GrantEpoch: p.GrantEpoch, Argv: p.Argv, Purpose: p.Purpose, Tool: projectTaskTool(p.Tool),
			Options: []string{uiprotocol.TaskPermissionAllowOnce, uiprotocol.TaskPermissionReject}, At: stamp(p.At),
		})
	}
	curRun := currentTaskRun(v)
	if v.Candidate != nil && (curRun == nil || v.Candidate.Run == curRun.Run) {
		snapDigest := ""
		if v.CodingSOP != nil && v.CodingSOP.PatchDigest == v.Candidate.PatchDigest {
			snapDigest = v.CodingSOP.SnapshotDigest
		}
		out.Artifacts = append(out.Artifacts, uiprotocol.TaskArtifactOut{
			Ref:            "patch/" + string(v.Candidate.ID),
			Kind:           "patch",
			CandidateID:    string(v.Candidate.ID),
			Run:            string(v.Candidate.Run),
			Baseline:       string(v.Candidate.Baseline),
			BaselineDigest: v.Candidate.BaselineDigest,
			TreeDigest:     v.Candidate.TreeDigest,
			PatchDigest:    v.Candidate.PatchDigest,
			SnapshotDigest: snapDigest,
		})
		if v.Verification != nil && v.Verification.Report != "" &&
			v.Verification.Candidate == v.Candidate.ID && v.Verification.Run == v.Candidate.Run {
			out.Artifacts = append(out.Artifacts, uiprotocol.TaskArtifactOut{
				Ref:            v.Verification.Report,
				Kind:           "report",
				CandidateID:    string(v.Candidate.ID),
				Run:            string(v.Candidate.Run),
				Baseline:       string(v.Candidate.Baseline),
				BaselineDigest: v.Candidate.BaselineDigest,
				TreeDigest:     v.Candidate.TreeDigest,
				PatchDigest:    v.Candidate.PatchDigest,
				VerifierDigest: v.Verification.VerifierDigest,
				SnapshotDigest: snapDigest,
			})
		}
	}
	if v.Verification != nil {
		verOut := &uiprotocol.TaskVerificationOut{
			Verdict:        string(v.Verification.Verdict),
			VerifierDigest: v.Verification.VerifierDigest,
			ReportRef:      v.Verification.Report,
			Reason:         v.Verification.Reason,
			Source:         uiprotocol.TaskVerificationSourceMachine,
		}
		machinePassed := v.Verification.Verdict == runmodel.VerdictVerified
		if rev := v.AcceptanceReview; rev != nil {
			if rev.Source != "" {
				verOut.Source = string(rev.Source)
			}
			machinePassed = rev.MachinePassed
			verOut.MachineSummary = sanitizePublicText(rev.MachineSummary)
			verOut.HumanReviewStatus = string(rev.Status)
			if rev.Status == runmodel.SteerReviewApproved || rev.Status == runmodel.SteerReviewRejected {
				verOut.HumanReviewed = true
			}
		} else if v.Verification.Verdict == runmodel.VerdictVerified {
			verOut.MachineSummary = "独立机器验收已通过"
		} else if v.Verification.Verdict == runmodel.VerdictRejected {
			verOut.MachineSummary = sanitizePublicText(v.Verification.Reason)
		}
		verOut.MachinePassed = &machinePassed
		out.Verification = verOut
	}
	if v.CodingSOP != nil {
		out.CodingSOP = projectCodingSOP(v.CodingSOP)
	}
	if v.Failure != nil {
		out.Failure = &uiprotocol.TaskFailureOut{Kind: string(v.Failure.Kind), Reason: v.Failure.Reason, Run: string(v.Failure.Run)}
	}
	if v.Checkpoint != nil {
		out.Checkpoint = &uiprotocol.TaskCheckpointOut{ID: string(v.Checkpoint.ID), Run: string(v.Checkpoint.Run), TreeDigest: v.Checkpoint.TreeDigest}
	}
	out.RecoveryContext = projectRecoveryContext(v.RecoveryContext)
	if act := projectTaskActivity(v.LatestActivity, activeTaskRun(v)); act != nil {
		out.LatestActivity = act
	}
	return out
}

func priorDelegationsReported(view taskruntime.TaskView) bool {
	current := view.LastRun
	if !view.IsCodingSOP || !view.Stage.Terminal() || view.ActiveRun != nil || view.Steer == nil ||
		current == nil || current.Attempt <= 1 || current.Attempt != view.Attempts ||
		view.GrantEpoch == 0 || current.GrantEpoch != view.GrantEpoch {
		return false
	}
	reportedAttempts := make(map[int]runmodel.RunID)
	reportedRuns := make(map[runmodel.RunID]struct{})
	for _, prior := range view.Steer.PriorEvidence {
		if prior.GrantEpoch != current.GrantEpoch || prior.DispatchStatus != runmodel.DispatchReported ||
			prior.Attempt < 1 || prior.Attempt >= current.Attempt || prior.Run == current.Run ||
			!taskRunIDPattern.MatchString(string(prior.Run)) {
			return false
		}
		if other, ok := reportedAttempts[prior.Attempt]; ok && other != prior.Run {
			return false
		}
		reportedAttempts[prior.Attempt] = prior.Run
		reportedRuns[prior.Run] = struct{}{}
	}
	return len(reportedAttempts) == current.Attempt-1 && len(reportedRuns) == len(reportedAttempts)
}

func projectTaskActivity(act *taskruntime.ActivityView, curRun *taskruntime.RunView) *uiprotocol.TaskActivityOut {
	if act == nil || act.Kind == "" || act.At.IsZero() || curRun == nil {
		return nil
	}
	if act.Run != string(curRun.Run) || act.GrantEpoch != curRun.GrantEpoch {
		return nil
	}
	// 活动时间早于本轮启动时刻时属于上一轮（或脏数据），不得冒充当前进展。
	if !curRun.StartedAt.IsZero() && act.At.Before(curRun.StartedAt) {
		return nil
	}
	return &uiprotocol.TaskActivityOut{
		Kind:       act.Kind,
		Label:      taskActivityLabel(act.Kind),
		Run:        act.Run,
		GrantEpoch: act.GrantEpoch,
		Phase:      act.Phase,
		At:         stamp(act.At),
	}
}

func taskActivityLabel(kind string) string {
	switch kind {
	case string(runmodel.EventCommandStarted):
		return "正在执行命令/工具"
	case string(runmodel.EventCommandFinished):
		return "刚完成命令/工具执行"
	case string(runmodel.EventAssistantText):
		return "正在生成输出"
	case string(runmodel.EventNativeSubagent):
		return "子代理活动更新"
	default:
		return "收到执行活动"
	}
}

// taskProblemTable 按优先级把内核错误折叠为稳定的错误码、说明与可重试标记，不外带底层错误文本。
var taskProblemTable = []errorProblemRow{
	{taskruntime.ErrConflict, uiprotocol.CodeConflict, "同一 command_id 已用于不同参数，未重新执行。", false},
	{taskruntime.ErrRevision, uiprotocol.CodeRevisionMismatch, "任务修订已变化，请刷新后重试。", false},
	{taskruntime.ErrDispatchUnknown, uiprotocol.CodeInvalidState, "原委托结果待核对，暂无法重新派发。", false},
	{roleprompt.ErrCodingSnapshotUnavailable, uiprotocol.CodeInvalidState, "编程提示词原快照待核对，暂无法继续执行。", false},
	{taskruntime.ErrStage, uiprotocol.CodeInvalidState, "当前阶段不允许该操作。", false},
	{taskruntime.ErrBusy, uiprotocol.CodeBusy, "已有运行处于活动状态，请等待或先取消。", true},
	{taskruntime.ErrNotFound, uiprotocol.CodeNotFound, "任务不存在。", false},
	{taskruntime.ErrLimit, uiprotocol.CodeBudgetExceeded, "超过任务运行时的预算上限。", false},
	{taskruntime.ErrUnavailable, uiprotocol.CodeCapabilityUnavailable, "后台没有提供该能力。", false},
	{taskruntime.ErrPermission, uiprotocol.CodeInvalidState, "权限请求已失效或与当前运行不匹配，未授予任何权限。", false},
	{taskruntime.ErrLocked, uiprotocol.CodeDependencyUnavailable, "任务状态目录被另一个后台持有。", true},
	{taskruntime.ErrClosed, uiprotocol.CodeDependencyUnavailable, "任务运行时正在停止。", true},
	{taskruntime.ErrStopUnconfirmed, uiprotocol.CodeDependencyUnavailable, "停止尚未确认，请稍后对账。", true},
	{taskruntime.ErrStorage, uiprotocol.CodeDependencyUnavailable, "任务状态或事件存储不可用，已暂停派发以避免重复执行。", true},
	{taskruntime.ErrCorrupt, uiprotocol.CodeInternal, "任务状态文件损坏，后台拒绝继续。", false},
	{taskruntime.ErrInvalid, uiprotocol.CodeInvalidArgument, "任务参数不合法。", false},
}

func taskProblem(err error) *uiprotocol.Problem {
	if err == nil {
		return nil
	}
	var hookErr *steerHookError
	if errors.As(err, &hookErr) && hookErr.prob != nil {
		return hookErr.prob
	}
	return matchErrorProblem(err, taskProblemTable, uiprotocol.CodeInternal, "任务操作失败。", false)
}
