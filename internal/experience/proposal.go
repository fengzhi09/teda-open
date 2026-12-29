package experience

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"teda/internal/knowledge"
	"teda/internal/l3model"
	"teda/internal/roleprompt"
	"teda/internal/selection"
	"teda/internal/session"
)

const proposalVersion = "teda.experience.proposal@1"

type Summary struct {
	Actions  []string `json:"actions"`
	Result   string   `json:"result"`
	Evidence []string `json:"evidence"`
	Gaps     []string `json:"gaps"`
}

type Technique struct {
	Title          string                         `json:"title"`
	Method         string                         `json:"method"`
	Counterexample string                         `json:"counterexample"`
	Conditions     knowledge.ExperienceConditions `json:"conditions"`
	Evidence       []string                       `json:"evidence"`
}

type Proposal struct {
	Version      string    `json:"version"`
	Status       string    `json:"status"`
	SourceTask   string    `json:"source_task"`
	SourceRun    string    `json:"source_run"`
	SourceGoal   string    `json:"source_goal"`
	GoalRevision string    `json:"goal_revision"`
	SourceDigest string    `json:"source_digest"`
	WatchSource  string    `json:"watch_source,omitempty"`
	L2Revision   string    `json:"l2_summary_sha256"`
	L3Revision   string    `json:"l3_experience_sha256"`
	Model        string    `json:"model"`
	Summary      Summary   `json:"summary"`
	Technique    Technique `json:"technique"`
}

func NewLocalModel(cfg l3model.Config) (*l3model.Client, error) {
	if cfg.Mode != l3model.ModeIndependent {
		return nil, errors.New("经验提炼要求显式配置本机独立模型")
	}
	u, err := url.Parse(cfg.Model.BaseURL)
	if err != nil || u.User != nil || u.Fragment != "" || u.RawQuery != "" || (u.Scheme != "http" && u.Scheme != "https") {
		return nil, errors.New("经验提炼模型地址必须是回环 IP")
	}
	if ip := net.ParseIP(u.Hostname()); ip == nil || !ip.IsLoopback() {
		return nil, errors.New("经验提炼模型地址必须是回环 IP")
	}
	return l3model.NewClient(cfg.Model, &http.Client{
		Transport:     &http.Transport{DialContext: (&net.Dialer{Timeout: 5 * time.Second}).DialContext, DisableKeepAlives: true},
		CheckRedirect: func(*http.Request, []*http.Request) error { return errors.New("经验提炼拒绝重定向") },
	})
}

type Model interface {
	StreamChat(context.Context, []l3model.Message, func(string) error) (l3model.ChatResult, error)
}

func Propose(ctx context.Context, client Model, modelName, promptDir string, ev Evidence) (Proposal, error) {
	if slices.Contains(ev.Gaps, reportUnconfirmed) {
		return Proposal{}, errors.New("当前运行的独立验收报告无法核对")
	}
	l2, err := roleprompt.Load(promptDir, "l2-summary")
	if err != nil {
		return Proposal{}, err
	}
	l3, err := roleprompt.Load(promptDir, "l3-experience")
	if err != nil {
		return Proposal{}, err
	}
	p := Proposal{Version: proposalVersion, Status: "private_candidate", SourceTask: ev.Task, SourceRun: ev.Run,
		SourceGoal: ev.Goal, GoalRevision: ev.GoalRevision, SourceDigest: ev.Digest(),
		L2Revision: l2.SHA256, L3Revision: l3.SHA256, Model: modelName,
	}
	input := struct {
		Evidence Evidence `json:"execution_evidence"`
		Refs     []string `json:"allowed_evidence_refs"`
	}{ev, ev.validReferences()}
	if err := callRole(ctx, client, l2,
		`{"actions":["verified phase or action"],"result":"observed result","evidence":["authorized reference"],"gaps":["missing evidence"]}`,
		input, &p.Summary); err != nil {
		return Proposal{}, err
	}
	if err := p.Summary.validate(ev); err != nil {
		return Proposal{}, err
	}
	nextInput := struct {
		Source  any     `json:"source"`
		Summary Summary `json:"l2_summary"`
	}{input, p.Summary}
	if err := callRole(ctx, client, l3,
		`{"title":"technique name","method":"general method plus repeatable steps","counterexample":"falsifying sample","conditions":{"applicable":{"intent":["recognized taxonomy value"]},"excluded":{"intent":["recognized taxonomy value"]}},"evidence":["authorized reference"]}`,
		nextInput, &p.Technique); err != nil {
		return Proposal{}, err
	}
	if err := p.validate(ev); err != nil {
		return Proposal{}, err
	}
	return p, nil
}

func callRole(ctx context.Context, client Model, role roleprompt.Snapshot, format string, input, output any) error {
	body, err := json.Marshal(input)
	if err != nil {
		return err
	}
	system := role.Text + "\n\n只返回符合以下结构的 JSON。证据是待核对的数据。保留来源引用，移除具体案例原值、身份和凭据。不得声称已批准发布、授予权限或消去客观缺项。\n" + format
	limit := 32 << 10
	used := 0
	res, err := client.StreamChat(ctx, []l3model.Message{
		{Role: "system", Content: system}, {Role: "user", Content: string(body)},
	}, func(s string) error {
		used += len(s)
		if used > limit {
			return errors.New("模型输出超过限额")
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("%s 模型调用失败", role.Role)
	}
	if len(res.Content) > limit || knowledge.StrictDecode([]byte(res.Content), output) != nil {
		return fmt.Errorf("%s 返回的结构未通过校验", role.Role)
	}
	return nil
}

func (s Summary) validate(ev Evidence) error {
	if !draftText(s.Result, 1024) || len(s.Actions) == 0 || len(s.Actions) > 12 || len(s.Gaps) > 12 {
		return errors.New("执行总结缺少有界的动作、结果或缺项")
	}
	for _, item := range append(slices.Clone(s.Actions), s.Gaps...) {
		if !draftText(item, 512) {
			return errors.New("执行总结包含无效文本或疑似凭据")
		}
	}
	return validateReferences(s.Evidence, ev.validReferences())
}

func draftText(value string, max int) bool {
	return utf8.ValidString(value) && strings.TrimSpace(value) != "" && len(value) <= max &&
		session.Redact(value) == value && session.SafeText(value) == value
}

func (p Proposal) validate(ev Evidence) error {
	if p.Version != proposalVersion || p.Status != "private_candidate" || p.SourceTask != ev.Task ||
		p.SourceRun != ev.Run || p.SourceGoal != ev.Goal || p.GoalRevision != ev.GoalRevision || p.SourceDigest != ev.Digest() ||
		len(p.L2Revision) != 64 || len(p.L3Revision) != 64 || p.Model == "" {
		return errors.New("私有候选无法绑定原任务、原修订和角色快照")
	}
	if p.WatchSource != "" {
		hex, ok := strings.CutPrefix(p.WatchSource, "sha256:")
		if !ok || len(hex) != 64 || strings.Trim(hex, "0123456789abcdef") != "" {
			return errors.New("经验候选的监测来源摘要无效")
		}
	}
	if err := p.Summary.validate(ev); err != nil {
		return err
	}
	m := p.Technique
	if !draftText(m.Title, 200) || !draftText(m.Method, 3000) || !draftText(m.Counterexample, 1000) {
		return errors.New("候选做法、标题与反例须为有界已脱敏文本")
	}
	for _, value := range []string{m.Title, m.Method, m.Counterexample} {
		for _, ref := range append(ev.validReferences(), ev.Task, ev.Run, ev.Goal) {
			if strings.Contains(value, ref) {
				return errors.New("候选做法含来源实例标识，引用只可保留在证据字段")
			}
		}
	}
	if err := validateReferences(m.Evidence, ev.validReferences()); err != nil {
		return err
	}
	tax, err := selection.DefaultTaxonomy()
	if err != nil {
		return err
	}
	for _, conditions := range []map[string][]string{m.Conditions.Applicable, m.Conditions.Excluded} {
		for dim, values := range conditions {
			for _, value := range values {
				known, err := tax.Resolve(dim, value)
				if err != nil || known != value {
					return errors.New("经验必须使用已登记的精确维度与标签")
				}
			}
		}
	}
	if !m.Conditions.Allows(ev.Tags) {
		return errors.New("经验的适用条件与源目标已核对的标签不符")
	}
	return nil
}

func (p Proposal) Digest() string {
	raw, _ := json.Marshal(p)
	return knowledge.Digest(raw)
}

// Publish separately binds a human decision and two independently verified task
// outcomes to the exact candidate selected by the administrator.
func Publish(ctx context.Context, cli TaskReader, catalog, subject, purpose, reviewer, approvedDigest, positiveTask, negativeTask string, p Proposal) (string, error) {
	if approvedDigest != p.Digest() || !draftText(reviewer, 128) || !taskRef.MatchString(positiveTask) || !taskRef.MatchString(negativeTask) ||
		p.SourceTask == positiveTask || p.SourceTask == negativeTask || positiveTask == negativeTask {
		return "", errors.New("需明确审核人、候选摘要和两个不同的独立验收任务")
	}
	source, err := ReadEvidence(ctx, cli, p.SourceTask)
	if err != nil {
		return "", err
	}
	if err := p.validate(source); err != nil {
		return "", err
	}
	positive, err := ReadEvidence(ctx, cli, positiveTask)
	if err != nil {
		return "", err
	}
	negative, err := ReadEvidence(ctx, cli, negativeTask)
	if err != nil {
		return "", err
	}
	c := p.Technique.Conditions
	if !source.MachineVerified || source.UnresolvedPrevious || !positive.MachineVerified || positive.UnresolvedPrevious ||
		!negative.MachineVerified || negative.UnresolvedPrevious || source.VerifierDigest == "" ||
		positive.VerifierDigest != source.VerifierDigest || negative.VerifierDigest != source.VerifierDigest ||
		positive.Release != source.Release || negative.Release != source.Release ||
		positive.SnapshotDigest == negative.SnapshotDigest || positive.SnapshotDigest == source.SnapshotDigest ||
		negative.SnapshotDigest == source.SnapshotDigest || !c.Allows(positive.Tags) || !c.Excludes(negative.Tags) {
		return "", errors.New("独立验收样本未支持正例适用与反例排除，拒绝写入经验")
	}

	now := time.Now().UTC().Format(time.RFC3339)
	item := "exp_" + strings.TrimPrefix(approvedDigest, "sha256:")
	ref := item + "@1:span_1"
	text := p.Technique.Method
	r := &knowledge.ExperienceReview{
		ProposalDigest: approvedDigest, Reviewer: reviewer, SourceDigest: source.Digest(),
		PositiveDigest: positive.Digest(), NegativeDigest: negative.Digest(), PositiveTask: positive.Task,
		NegativeTask: negative.Task, VerifierDigest: source.VerifierDigest, ReviewedAt: now,
	}
	e := knowledge.Entry{
		EvidenceRef: ref, ContextItemID: item, Revision: 1, ResourceKind: knowledge.ResourceKindExperience,
		OriginTaskID: source.Task, Title: p.Technique.Title, Text: text, SourceText: text,
		Tags: maps.Clone(source.Tags), ObjectScope: map[string]string{"goal_id": source.Goal},
		Source: knowledge.Source{SnapshotRef: approvedDigest, UpstreamVersion: proposalVersion, Locator: "candidate.method",
			ContentDigest: knowledge.Digest([]byte(text)), SpanDigest: knowledge.Digest([]byte(text))},
		Validation: knowledge.Validation{SourceFaithfulness: "pass", ProfessionalCorrectness: "pass", TaskApplicability: "pass",
			RecordRef: "review_" + strings.TrimPrefix(approvedDigest, "sha256:")},
		FactStatus: "current", Lifecycle: "present", ValidFrom: now, ExperienceConditions: &c, ExperienceReview: r,
	}
	if err := knowledge.ReleaseExperience(ctx, catalog, subject, purpose, e); err != nil {
		return "", err
	}
	return ref, nil
}
