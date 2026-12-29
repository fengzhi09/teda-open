package backend

import (
	"context"
	"fmt"
	"strings"
	"time"

	"teda/internal/collab/person"
)

// playtestLocalArtifact 是受信本机适配器从真实任务运行与独立收据核对出的实物事实。
// SpaceID 由调用方从受信空间配置补充，客户端不能提供其中任何字段。
type playtestLocalArtifact struct {
	WorkspaceID      string
	ProjectRef       string
	Task             person.TaskBinding
	RunID            string
	CandidateID      string
	BuildKind        string
	Build            person.Artifact
	Title            string
	GoalSpecRevision uint64
	RequestRevision  uint64
}

// actionScope 把已核实的实物事实与调用方受信解析出的本人、角色、授权代次和期限组合为作用域。
func (a playtestLocalArtifact) actionScope(spaceID, personID, role string, authGeneration uint64, expiresAt time.Time) (personActionScope, error) {
	if !validCollabPersonID(spaceID) || !validCollabPersonID(personID) || !validCollabPersonID(role) {
		return personActionScope{}, fmt.Errorf("%w: %w: person scope", errCollabPersonScope, person.ErrInvalid)
	}
	task := a.Task
	task.SpaceID = spaceID
	return personActionScope{
		Task: task, PersonID: personID, Role: role, RunID: a.RunID,
		AuthorizationGeneration: authGeneration, ExpiresAt: expiresAt, Build: a.Build,
	}, nil
}

// resolveLocalPlaytestArtifact 只接受内部解析出的 task/run/candidate 与受信 buildKind 选择（apk 或 web），
// 复用真实交付上下文与只读候选校验，仅核对所选格式的实际收据；全部磁盘 I/O 在 ledger.Update 之外完成，
// 缺收据或旧任务返回具体缺口。选择只负责定位，文件名、摘要、目标修订与任务版本都只取自宿主记录。
func (s *Service) resolveLocalPlaytestArtifact(ctx context.Context, taskID, runID, candidateID, buildKind string) (playtestLocalArtifact, error) {
	var out playtestLocalArtifact
	gap := func(err error) (playtestLocalArtifact, error) {
		return out, fmt.Errorf("%w: %v", errCollabPersonArtifact, err)
	}
	if s == nil {
		return out, fmt.Errorf("%w: backend service unavailable", errCollabPersonArtifact)
	}
	if err := ctx.Err(); err != nil {
		return out, fmt.Errorf("%w: %v", errCollabPersonArtifact, err)
	}
	if !validCollabPersonID(taskID) || !validCollabPersonID(runID) || !validCollabPersonID(candidateID) ||
		!validCollabPersonBuildKind(buildKind) {
		return out, fmt.Errorf("%w: %w: task/run/candidate/build kind", errCollabPersonArtifact, errCollabPersonScope)
	}
	guard, prob := s.validateDeliveryGuardMode(ctx, deliveryGuardInput{
		taskID: taskID, expectedRun: runID, expectedCandidateID: candidateID,
	}, true)
	if prob != nil {
		return gap(fmt.Errorf("%s", prob.Message))
	}
	if prob := s.openCandidateReadFS(ctx, guard); prob != nil {
		return gap(fmt.Errorf("%s", prob.Message))
	}
	var fileName, sha string
	var binding CodingCandidateReadBinding
	switch buildKind {
	case collabPersonBuildAPK:
		apk, found, apkProb := s.loadCandidateReceipt(guard, false)
		if apk.File != nil {
			_ = apk.File.Close()
		}
		if apkProb != nil {
			return gap(fmt.Errorf("%s", apkProb.Message))
		}
		if !found {
			return gap(fmt.Errorf("冻结候选缺少经复核的独立 APK 构建收据"))
		}
		fileName, sha, binding = apk.Meta.FileName, apk.Meta.SHA256, apk.Binding
	case collabPersonBuildWeb:
		web, found, webProb := s.loadCandidateWebReceipt(guard, false)
		if web.File != nil {
			_ = web.File.Close()
		}
		if webProb != nil {
			return gap(fmt.Errorf("%s", webProb.Message))
		}
		if !found {
			return gap(fmt.Errorf("冻结候选缺少经复核的独立网页构建收据"))
		}
		fileName, sha, binding = web.Meta.FileName, web.Meta.SHA256, web.Binding
	default:
		return gap(fmt.Errorf("%w: unsupported build kind", errCollabPersonScope))
	}
	if !validCollabPersonID(fileName) || !validCollabPersonDigest(sha) {
		return gap(fmt.Errorf("收据中的产物标识或摘要不合法"))
	}
	dc := guard.dc
	if dc.TaskID != taskID || string(dc.Candidate.Run) != runID || string(dc.Candidate.ID) != candidateID {
		return gap(fmt.Errorf("当前任务运行或候选与请求不一致"))
	}
	expected := guard.readBinding()
	if binding.TaskID != expected.TaskID || binding.Run != expected.Run || binding.CandidateID != expected.CandidateID ||
		binding.WorkspaceRef != expected.WorkspaceRef || binding.GoalID != expected.GoalID ||
		binding.TreeDigest != expected.TreeDigest || binding.PatchDigest != expected.PatchDigest {
		return gap(fmt.Errorf("独立收据绑定与当前任务运行或候选不一致"))
	}
	goalID := strings.TrimSpace(dc.CodingGoalID)
	if goalID == "" {
		return gap(fmt.Errorf("任务未绑定原目标，无法建立本人请求作用域"))
	}
	st, prob := s.openBoardStore()
	if prob != nil {
		return gap(fmt.Errorf("%s", prob.Message))
	}
	g, err := st.GetGoal(goalID)
	if err != nil {
		return gap(fmt.Errorf("原目标不可读"))
	}
	if !isCodingSuiteBound(g) {
		return gap(fmt.Errorf("原目标未绑定当前编码套件"))
	}
	link, ok := g.ActiveTaskLink()
	if !ok || link.TaskID != dc.TaskID {
		return gap(fmt.Errorf("原目标没有指向当前任务的有效 TaskLink"))
	}
	if g.SpecRevision == 0 || link.SpecRevision == 0 || link.SpecRevision != g.SpecRevision {
		return gap(fmt.Errorf("原目标有效 TaskLink 的 SpecRevision 与目标当前规格不一致"))
	}
	boundRev, boundSpecRev, parsed := parseCodingGoalRevision(dc.CodingGoalRevision)
	if !parsed || boundRev == 0 || boundRev > link.GoalRevision || boundRev > g.Revision {
		return gap(fmt.Errorf("任务缺少可与原目标 TaskLink 核对的目标修订"))
	}
	if boundSpecRev > 0 && boundSpecRev != g.SpecRevision {
		return gap(fmt.Errorf("任务绑定的规格修订与目标当前 SpecRevision 不一致"))
	}
	title := strings.TrimSpace(g.Title)
	if title == "" || !validCollabPersonText(title) {
		return gap(fmt.Errorf("原目标缺少可用标题"))
	}
	if dc.Revision == 0 {
		return gap(fmt.Errorf("当前任务缺少可核对的请求修订"))
	}
	workspaceID := strings.TrimSpace(s.WorkspaceID())
	if !validCollabPersonID(workspaceID) || guard.workspace == nil || !validCollabPersonID(guard.workspace.Ref) {
		return gap(fmt.Errorf("后台工作空间或登记工程不可核对"))
	}
	out = playtestLocalArtifact{
		WorkspaceID: workspaceID,
		ProjectRef:  guard.workspace.Ref,
		Task: person.TaskBinding{
			ProjectID: guard.workspace.Ref, GoalID: g.ID, GoalRevision: boundRev, TaskID: dc.TaskID,
		},
		RunID: string(dc.Candidate.Run), CandidateID: string(dc.Candidate.ID),
		BuildKind: buildKind, Build: person.Artifact{ID: fileName, Digest: sha},
		Title: title, GoalSpecRevision: g.SpecRevision, RequestRevision: dc.Revision,
	}
	if out.RunID != runID || out.CandidateID != candidateID {
		return playtestLocalArtifact{}, fmt.Errorf("%w: 收据解析结果与请求的当前运行或候选不一致", errCollabPersonArtifact)
	}
	return out, nil
}
