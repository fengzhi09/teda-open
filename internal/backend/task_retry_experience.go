package backend

import (
	"context"
	"errors"
	"os"
	"strings"

	"teda/internal/knowledge"
	"teda/internal/knowledgeclient"
	"teda/internal/runmodel"
	"teda/internal/taskruntime"
	"teda/internal/uiprotocol"
)

func loadRetryExperienceCatalog() (*knowledge.CodingRetryCatalog, error) {
	path := strings.TrimSpace(os.Getenv(knowledge.RetryExperienceCatalogEnv))
	if path == "" {
		return nil, nil
	}
	purpose := strings.TrimSpace(os.Getenv("TEDA_PURPOSE"))
	if purpose == "" {
		purpose = knowledgeclient.DefaultPurpose
	}
	return knowledge.NewCodingRetryCatalog(path, os.Getenv("TEDA_RETRIEVAL_TOKEN"), purpose)
}

func (s *Service) retryTask(ctx context.Context, a uiprotocol.TasksRetryArgs) (uiprotocol.TaskDetailOut, *uiprotocol.Problem) {
	call := taskCommandCall{
		in:   taskCommandInput{a.CommandID, a.TaskID, a.ExpectedRevision, a.ExpectedBackendInstanceID},
		opts: taskCommandOpts{checkRegistration: true, checkBoundGoal: true},
		run:  (*taskruntime.Runtime).Retry,
	}
	if s.retryExperience != nil {
		call.run = func(rt *taskruntime.Runtime, ctx context.Context, commandID, taskID string, revision uint64) (taskruntime.TaskView, error) {
			return rt.RetryWithExperience(ctx, commandID, taskID, revision, s.resolveRetryExperience)
		}
	}
	return s.execTaskCommand(ctx, call)
}

func (s *Service) resolveRetryExperience(ctx context.Context, spec runmodel.RunSpec) ([]taskruntime.RetryExperienceMethod, bool, error) {
	id := spec.Spec.CodingSOP.GoalID
	unlock := lockCodingGoal(s.boardWorkspaceID() + ":" + id)
	defer unlock()
	view, err := s.tasks.cfg.Runtime.Get(ctx, string(spec.Task))
	if err != nil || view.ActiveRun == nil || view.ActiveRun.Run != spec.Run || view.GrantEpoch != spec.GrantEpoch ||
		codingTaskGoalID(view) != id || !s.taskBelongsToWorkspace(view) {
		return nil, false, errors.New("重试运行、工程、目标或授权代次已变化")
	}
	if prob := s.tasks.guardRegistration(view.ID); prob != nil {
		return nil, false, errors.New(prob.Message)
	}
	if prob := s.validateBoundCodingGoalActive(ctx, view); prob != nil {
		return nil, false, errors.New(prob.Message)
	}
	board, prob := s.openBoardStore()
	if prob != nil {
		return nil, false, errors.New(prob.Message)
	}
	g, err := board.GetGoal(id)
	_, specRevision, bound := parseCodingGoalRevision(codingTaskGoalRevision(view))
	if err != nil || !bound || specRevision != g.SpecRevision || !codingGoalLinkMatches(g, view) {
		return nil, false, errors.New("当前目标或目标修订无法核对")
	}
	dims := fromGoalbookDimensions(g.Suite.Dimensions)
	if dims == nil {
		return nil, false, nil
	}
	tags := make(map[string][]string)
	for _, d := range activeBoardDimEntries(*dims) {
		tags[d.key] = []string{d.value}
	}
	ws := s.tasks.workspaceForRoot(view.SourceRoot)
	methods, allowed, err := s.retryExperience.Resolve(ctx, knowledge.CodingRetryTarget{
		TaskID: view.ID, WorkspaceID: s.boardWorkspaceID(), WorkspaceRef: ws.Ref,
		PrimaryWorkspace: cleanRealPath(s.cfg.Workspace) == cleanRealPath(view.SourceRoot),
		GoalID:           g.ID, GoalSpecRevision: g.SpecRevision, VerifierDigest: view.VerifierDigest, Dimensions: tags,
	})
	if err != nil {
		return nil, false, err
	}
	out := make([]taskruntime.RetryExperienceMethod, 0, len(methods))
	for _, m := range methods {
		out = append(out, taskruntime.RetryExperienceMethod{
			RetryExperienceRef: taskruntime.RetryExperienceRef{
				EvidenceRef: m.EvidenceRef, Revision: m.Revision, Digest: m.Digest,
			},
			Text: m.Text, BindingRevision: m.BindingRevision,
		})
	}
	return out, allowed, nil
}

func projectRetryExperience(report *taskruntime.RetryExperienceReport) *uiprotocol.TaskRetryExperienceOut {
	if report == nil {
		return nil
	}
	out := &uiprotocol.TaskRetryExperienceOut{Status: report.Status}
	for _, r := range report.Refs {
		out.Refs = append(out.Refs, uiprotocol.TaskRetryExperienceRef{EvidenceRef: r.EvidenceRef, Revision: r.Revision, Digest: r.Digest})
	}
	return out
}
