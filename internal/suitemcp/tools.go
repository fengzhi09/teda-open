package suitemcp

import (
	"context"
	"encoding/json"
	"fmt"
	"path"
	"slices"
	"sort"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"teda/internal/builtins"
	"teda/internal/goalbook"
	"teda/internal/presales"
	"teda/internal/resource"
	"teda/internal/resourceapi"
)

var extraDisallowedAskTerms = []string{
	"授权", "审批", "批准", "提权", "管理员", "管理权限", "切换目标", "切换套件",
	"取消目标", "暂停目标", "恢复目标", "完成目标", "跳过检查", "直接发送", "自动执行",
	"下单", "锁库存", "approve", "approval", "authorize", "authorization",
	"escalate", "privilege", "sudo", "admin", "grant", "revoke", "send_message",
}

var presalesPartOrder = []string{
	presales.PartClarify,
	presales.PartEvidence,
	presales.PartSelect,
	presales.PartCompose,
	presales.PartReview,
}

type codingWorkflowArgs struct {
	Phase  string `json:"phase,omitempty" jsonschema:"可选：all、execute 或 verify，默认 all"`
	StepID string `json:"step_id,omitempty" jsonschema:"可选：按节点 ID 过滤单个流程节点"`
}

type presalesRulesArgs struct {
	Part string `json:"part,omitempty" jsonschema:"可选：sop、clarify、evidence、select、compose 或 review"`
}

type questionAnswerArgs struct{}

type workflowGraphDoc struct {
	SchemaVersion int                `json:"schema_version"`
	SOPID         string             `json:"sop_id"`
	Kind          string             `json:"kind"`
	ArtifactType  string             `json:"artifact_type"`
	Steps         []workflowStepSpec `json:"steps"`
}

type workflowStepSpec struct {
	ID        string   `json:"id"`
	DependsOn []string `json:"depends_on,omitempty"`
	Run       struct {
		Kind string `json:"kind"`
		Ref  string `json:"ref"`
	} `json:"run"`
	Requires []string          `json:"requires,omitempty"`
	Inputs   map[string]string `json:"inputs,omitempty"`
	Outputs  map[string]string `json:"outputs,omitempty"`
}

// ToolDefinitions 返回内置套件的静态工具定义和共有的澄清答复入口。
func ToolDefinitions() ([]*mcp.Tool, error) {
	var runtime Runtime
	return resourceapi.SuiteHookDefinitions(runtime.suiteHooks(false))
}

func (r *Runtime) suiteHooks(questionReadOnly bool) []resourceapi.SuiteToolHook {
	openWorld := false
	return []resourceapi.SuiteToolHook{
		resourceapi.NewSuiteToolHook(
			builtins.SourceBuiltin,
			builtins.PackageCodingID,
			&mcp.Tool{
				Name:        ToolCodingWorkflow,
				Description: "【只读】查询当前绑定编码目标的流程节点（执行图与验收图）、固定版本与可读规则清单；不执行代码图、不修改工程、不自动审批。",
				Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: &openWorld},
			},
			r.handleCodingWorkflowInspect,
		),
		resourceapi.NewSuiteToolHook(
			builtins.SourceBuiltin,
			builtins.PackageCustomerService,
			&mcp.Tool{
				Name:        ToolPresalesRules,
				Description: "【只读】查询当前绑定女装售前目标的固定版本、总纲与五篇可读分篇规则索引及边界；无发送、下单或写入权限。",
			},
			r.handlePresalesRulesInspect,
		),
		r.questionAnswerHook(questionReadOnly),
	}
}

func (r *Runtime) questionAnswerHook(readOnly bool) resourceapi.SuiteToolHook {
	openWorld := false
	return resourceapi.NewSuiteToolHook(
		builtins.SourceBuiltin,
		"",
		&mcp.Tool{
			Name:        ToolQuestionAnswer,
			Description: "取回当前受限实例的普通澄清答复；规划等待点会记录消费回执。",
			Annotations: &mcp.ToolAnnotations{ReadOnlyHint: readOnly, OpenWorldHint: &openWorld},
		},
		r.handleQuestionAnswerGet,
	)
}

func (r *Runtime) verifyBoundGoal(ctx context.Context, binding resourceapi.Binding, action string) (goalbook.Goal, error) {
	freshBinding, g, err := r.authorizer.verifyLive(ctx)
	if err != nil {
		return goalbook.Goal{}, err
	}
	if freshBinding.GoalID != binding.GoalID {
		return goalbook.Goal{}, resourceapi.NewProblem("AccessDenied", "目标绑定已变更，已拒绝"+action+"。")
	}
	return g, nil
}

func (r *Runtime) handleQuestionAnswerGet(ctx context.Context, binding resourceapi.Binding, _ questionAnswerArgs) (any, error) {
	var q goalbook.Question
	var ok bool
	if r.authorizer.continuation != nil {
		var err error
		q, err = r.consumeQuestionAnswer(ctx, binding)
		if err != nil {
			return nil, err
		}
		ok = true
	} else {
		if _, err := r.verifyBoundGoal(ctx, binding, "读取答案"); err != nil {
			return nil, err
		}
		q, ok = r.authorizer.answeredQuestion()
	}
	if !ok {
		return nil, resourceapi.NewProblem("EvidenceUnavailable", "当前实例没有已答复的普通澄清问题。")
	}
	out := map[string]any{
		"goal_id":     q.GoalID,
		"question_id": q.ID,
		"question":    q.Prompt,
		"kind":        q.Kind,
		"status":      q.Status,
		"read_only":   q.Continuation == nil,
		"answer": map[string]any{
			"selected_ids": q.Answer.SelectedIDs,
			"used_custom":  q.Answer.UsedCustom,
			"custom_text":  q.Answer.CustomText,
			"text":         q.Answer.Text,
			"answered_at":  q.Answer.AnsweredAt,
		},
	}
	if q.Continuation != nil {
		out["continuation"] = q.Continuation
	}
	return out, nil
}

// handleAskUser 将受限目标模式下的普通业务澄清问题经 goalbook.Ask 落盘，供宿主看板（F2）回答。
func (r *Runtime) handleAskUser(ctx context.Context, binding resourceapi.Binding, in resourceapi.AskUserInput) (*resourceapi.AskUserOutput, error) {
	r.askMu.Lock()
	defer r.askMu.Unlock()

	q := strings.TrimSpace(in.Question)
	texts := append(append([]string{q, in.Subject}, in.MissingFields...), in.Options...)
	if resourceapi.MatchesAnyTerm(texts, extraDisallowedAskTerms) {
		return nil, resourceapi.NewProblem("AccessDenied", "普通澄清工具禁止要求凭据、授权、审批或操控流程，凭据与授权仅限受信宿主发起。")
	}

	g, err := r.verifyBoundGoal(ctx, binding, "提交问题")
	if err != nil {
		return nil, err
	}

	cleanedOpts := resourceapi.CleanNonEmpty(in.Options)
	kindStr, err := resourceapi.NormalizePlainAskKind(in.Kind, len(cleanedOpts) > 0)
	if err != nil {
		return nil, err
	}
	kind := goalbook.QuestionKind(kindStr)
	opts, err := buildQuestionOptions(cleanedOpts)
	if err != nil {
		return nil, err
	}
	if (kind == goalbook.QuestionSingle || kind == goalbook.QuestionMulti) && len(opts) == 0 {
		return nil, resourceapi.NewProblem("InvalidQuery", fmt.Sprintf("题型 %s 至少需要提供一个候选项。", kind))
	}

	cleanedFields := resourceapi.CleanNonEmpty(in.MissingFields)
	purpose := "普通业务条件澄清"
	if len(cleanedFields) > 0 {
		purpose = "补齐业务条件: " + strings.Join(cleanedFields, ", ")
	}
	spec := goalbook.QuestionSpec{
		Subject:     strings.TrimSpace(in.Subject),
		Kind:        kind,
		Prompt:      q,
		Options:     opts,
		AllowCustom: in.AllowCustom,
		Purpose:     purpose,
	}
	if planning, ok := ctx.Value(planningQuestionKey{}).(goalbook.QuestionSpec); ok {
		spec = planning
	}
	updatedGoal, rec, err := r.authorizer.ask(r.goalStore, goalbook.AskInput{
		CommandMeta: goalbook.CommandMeta{
			CommandID:        strings.TrimSpace(in.CommandID),
			ExpectedRevision: r.authorizer.snap.GoalRevision,
		},
		GoalID:       g.ID,
		QuestionSpec: spec,
	})
	if err != nil {
		return nil, mapGoalbookError(err)
	}
	qID := rec.ResultID
	if qID == "" && updatedGoal.PendingQuestion != nil {
		qID = updatedGoal.PendingQuestion.ID
	}
	return &resourceapi.AskUserOutput{
		Status:        "needs_clarification",
		GoalID:        updatedGoal.ID,
		QuestionID:    qID,
		QuestionKind:  kindStr,
		GoalRevision:  updatedGoal.Revision,
		Replayed:      rec.Replayed,
		Question:      q,
		MissingFields: cleanedFields,
		Options:       cleanedOpts,
		Notice:        "已写入当前目标待答问题，供宿主看板（F2）回答；本工具不能收集凭据、授予权限或操控流程。",
	}, nil
}

func (r *Runtime) verifySuitePackage(ctx context.Context, caller resource.Caller, wantPkgID, suiteLabel string) (BoundSnapshot, goalbook.Goal, resource.SearchItem, error) {
	_, g, err := r.authorizer.verifyLive(ctx)
	if err != nil {
		return BoundSnapshot{}, goalbook.Goal{}, resource.SearchItem{}, err
	}
	snap := r.authorizer.snap
	if snap.PackageID != wantPkgID {
		return BoundSnapshot{}, goalbook.Goal{}, resource.SearchItem{}, resourceapi.NewProblem("AccessDenied", "当前目标未绑定"+suiteLabel+"。")
	}
	item, err := verifyPackageLive(ctx, r.catalog.Service(), caller, snap.PackageID, snap.PackageRevision, snap.ManifestDigest)
	if err != nil {
		return BoundSnapshot{}, goalbook.Goal{}, resource.SearchItem{}, err
	}
	return snap, g, item, nil
}

func (r *Runtime) fetchPackageFile(ctx context.Context, caller resource.Caller, snap BoundSnapshot, relPath, expectedDigest string) (*resource.FetchResult, error) {
	res, err := r.catalog.Service().Fetch(ctx, caller, resource.FetchRequest{
		Ref: resource.Ref{
			Source:    builtins.SourceBuiltin,
			PackageID: snap.PackageID,
			Revision:  snap.PackageRevision,
			RelPath:   relPath,
		},
		ExpectedDigest: expectedDigest,
	})
	if err != nil {
		return nil, resourceapi.MapError(err)
	}
	return res, nil
}

func suiteInspectBase(snap BoundSnapshot, g goalbook.Goal, item resource.SearchItem, artifactType string, extraSummary map[string]any) map[string]any {
	pendingQID := ""
	if g.PendingQuestion != nil {
		pendingQID = g.PendingQuestion.ID
	}
	summary := map[string]any{
		"constraints":          g.Constraints,
		"acceptance":           g.Acceptance,
		"has_pending_question": g.PendingQuestion != nil,
		"pending_question_id":  pendingQID,
		"delivery_count":       len(g.Deliveries),
	}
	for k, v := range extraSummary {
		summary[k] = v
	}
	return map[string]any{
		"goal_id":          g.ID,
		"goal_title":       g.Title,
		"goal_status":      g.Status,
		"goal_revision":    g.Revision,
		"spec_revision":    g.SpecRevision,
		"suite_id":         snap.SuiteID,
		"suite_revision":   snap.SuiteRevision,
		"package_id":       snap.PackageID,
		"package_revision": snap.PackageRevision,
		"manifest_digest":  item.Ref.SHA256,
		"artifact_type":    artifactType,
		"read_only":        true,
		"goal_summary":     summary,
	}
}

func assetRefMap(snap BoundSnapshot, a resource.AssetMeta) map[string]any {
	return map[string]any{
		"rel_path":     a.RelPath,
		"sha256":       a.SHA256,
		"byte_size":    a.ByteSize,
		"resource_uri": resourceapi.ResourceURI(builtins.SourceBuiltin, snap.PackageID, snap.PackageRevision, "", a.RelPath),
	}
}

func (r *Runtime) handleCodingWorkflowInspect(ctx context.Context, binding resourceapi.Binding, in codingWorkflowArgs) (any, error) {
	phase := strings.ToLower(strings.TrimSpace(in.Phase))
	if phase == "" {
		phase = "all"
	}
	if phase != "all" && phase != "execute" && phase != "verify" {
		return nil, resourceapi.NewProblem("InvalidQuery", "phase 仅支持 all、execute 或 verify。")
	}
	stepID := strings.TrimSpace(in.StepID)

	snap, g, item, err := r.verifySuitePackage(ctx, binding.Caller, builtins.PackageCodingID, "编码套件")
	if err != nil {
		return nil, err
	}

	pendingApprovals := 0
	for _, ap := range g.Approvals {
		if ap.Decision == goalbook.ApprovalPending {
			pendingApprovals++
		}
	}
	out := suiteInspectBase(snap, g, item, "reviewable_patch@1", map[string]any{
		"run_count":              len(g.Runs),
		"pending_approval_count": pendingApprovals,
	})
	matchedStep := false
	for _, spec := range []struct{ name, file, key string }{
		{"execute", "coding.execute.json", "execute_graph"},
		{"verify", "coding.verify.json", "verify_graph"},
	} {
		if phase != "all" && phase != spec.name {
			continue
		}
		gm, found, gErr := r.loadCodingGraph(ctx, binding.Caller, snap, spec.file, stepID)
		if gErr != nil {
			return nil, gErr
		}
		out[spec.key] = gm
		matchedStep = matchedStep || found
	}
	if stepID != "" && !matchedStep {
		return nil, resourceapi.NewProblem("EvidenceUnavailable", fmt.Sprintf("未在编码流程图中找到节点 %q。", stepID))
	}

	docs := make([]map[string]any, 0, len(item.Assets))
	for _, a := range item.Assets {
		m := assetRefMap(snap, a)
		m["kind"] = a.Kind
		docs = append(docs, m)
	}
	sort.Slice(docs, func(i, j int) bool { return docs[i]["rel_path"].(string) < docs[j]["rel_path"].(string) })

	out["auto_execute"] = false
	out["auto_approve"] = false
	out["allow_workspace_write"] = false
	out["entry_resource_uri"] = resourceapi.ResourceURI(builtins.SourceBuiltin, snap.PackageID, snap.PackageRevision, "", "")
	out["skill_uri"] = resourceapi.SkillURI(builtins.SourceBuiltin, snap.PackageRevision, snap.PackageID)
	out["readable_docs"] = docs
	return out, nil
}

func (r *Runtime) loadCodingGraph(ctx context.Context, caller resource.Caller, snap BoundSnapshot, relPath, stepFilter string) (map[string]any, bool, error) {
	fetched, err := r.fetchPackageFile(ctx, caller, snap, relPath, "")
	if err != nil {
		return nil, false, err
	}
	var doc workflowGraphDoc
	if err := json.Unmarshal(fetched.Content, &doc); err != nil {
		return nil, false, resourceapi.NewProblem("DependencyUnavailable", fmt.Sprintf("解析编码流程图 %s 失败。", relPath))
	}
	steps := doc.Steps
	found := false
	if stepFilter != "" {
		filtered := make([]workflowStepSpec, 0, 1)
		for _, s := range doc.Steps {
			if s.ID == stepFilter {
				filtered = append(filtered, s)
				found = true
			}
		}
		steps = filtered
	}
	return map[string]any{
		"sop_id":        doc.SOPID,
		"kind":          doc.Kind,
		"artifact_type": doc.ArtifactType,
		"rel_path":      fetched.RelPath,
		"sha256":        fetched.SHA256,
		"resource_uri":  resourceapi.ResourceURI(builtins.SourceBuiltin, snap.PackageID, snap.PackageRevision, "", fetched.RelPath),
		"step_count":    len(steps),
		"steps":         steps,
	}, found, nil
}

func (r *Runtime) handlePresalesRulesInspect(ctx context.Context, binding resourceapi.Binding, in presalesRulesArgs) (any, error) {
	part := strings.ToLower(strings.TrimSpace(in.Part))
	if part != "" {
		if part == "send" || part == "order" || part == "write" || strings.ContainsAny(part, `/\`) || strings.Contains(part, "..") {
			return nil, resourceapi.NewProblem("AccessDenied", "售前客服套件为只读规则与起草辅助，禁止发送、下单或越界路径访问。")
		}
		if part != presales.PartEntry && !slices.Contains(presalesPartOrder, part) {
			return nil, resourceapi.NewProblem("InvalidQuery", "未知分篇，仅支持 sop、clarify、evidence、select、compose 或 review。")
		}
	}

	snap, g, item, err := r.verifySuitePackage(ctx, binding.Caller, builtins.PackageCustomerService, "售前客服套件")
	if err != nil {
		return nil, err
	}

	assetByPart := make(map[string]resource.AssetMeta, len(item.Assets))
	for _, a := range item.Assets {
		if a.RelPath == item.Document {
			assetByPart[presales.PartEntry] = a
			continue
		}
		pName := strings.TrimSuffix(path.Base(a.RelPath), ".md")
		if slices.Contains(presalesPartOrder, pName) {
			assetByPart[pName] = a
		}
	}
	entryAsset, ok := assetByPart[presales.PartEntry]
	if !ok {
		return nil, resourceapi.NewProblem("EvidenceUnavailable", "售前客服套件缺少总纲文件记录。")
	}

	parts := make([]map[string]any, 0, len(presalesPartOrder))
	for _, pName := range presalesPartOrder {
		if part != "" && part != presales.PartEntry && part != pName {
			continue
		}
		a, exists := assetByPart[pName]
		if !exists {
			continue
		}
		entry := assetRefMap(snap, a)
		entry["part"] = pName
		if part == pName {
			fetched, fErr := r.fetchPackageFile(ctx, binding.Caller, snap, a.RelPath, a.SHA256)
			if fErr != nil {
				return nil, fErr
			}
			entry["heading"] = firstMarkdownHeading(string(fetched.Content))
			entry["verified_readable"] = true
		}
		parts = append(parts, entry)
	}

	entryFetched, err := r.fetchPackageFile(ctx, binding.Caller, snap, entryAsset.RelPath, entryAsset.SHA256)
	if err != nil {
		return nil, err
	}
	entryMap := assetRefMap(snap, entryAsset)
	entryMap["heading"] = firstMarkdownHeading(string(entryFetched.Content))
	entryMap["skill_uri"] = resourceapi.SkillURI(builtins.SourceBuiltin, snap.PackageRevision, snap.PackageID)

	out := suiteInspectBase(snap, g, item, "recommendation_draft@1", nil)
	out["allow_send"] = false
	out["allow_order_write"] = false
	out["forbidden_operations"] = []string{"send", "order", "lock_inventory", "after_sales"}
	out["scope"] = map[string]any{
		"workspace_id": binding.Caller.WorkspaceID,
		"store_id":     binding.Caller.StoreID,
		"brand_id":     binding.Caller.BrandID,
		"team_id":      binding.Caller.TeamID,
	}
	out["entry"] = entryMap
	out["parts"] = parts
	return out, nil
}

func buildQuestionOptions(cleaned []string) ([]goalbook.QuestionOption, error) {
	if len(cleaned) == 0 {
		return nil, nil
	}
	if len(cleaned) > 20 {
		return nil, resourceapi.NewProblem("BudgetExceeded", "候选项数量超出限制。")
	}
	opts := make([]goalbook.QuestionOption, 0, len(cleaned))
	for i, label := range cleaned {
		opts = append(opts, goalbook.QuestionOption{
			ID:    fmt.Sprintf("opt_%d", i+1),
			Label: label,
		})
	}
	return opts, nil
}

func firstMarkdownHeading(content string) string {
	for _, line := range strings.Split(content, "\n") {
		if trimmed := strings.TrimSpace(line); strings.HasPrefix(trimmed, "#") {
			return strings.TrimSpace(strings.TrimLeft(trimmed, "#"))
		}
	}
	return ""
}
