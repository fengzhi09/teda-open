package suitemcp

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"path/filepath"
	"slices"

	"teda/internal/feedback"
	"teda/internal/goalbook"
	"teda/internal/interactionbridge"
	"teda/internal/resourceapi"
)

const askBindingLabel = "咨询宿主绑定"

type askBinding struct {
	WorkspaceID        string     `json:"workspace_id"`
	ProjectID          string     `json:"project_id"`
	ProjectRoot        string     `json:"project_root"`
	ReadRoots          []string   `json:"read_roots,omitempty"`
	PermissionScope    string     `json:"permission_scope"`
	ScorerVersion      string     `json:"scorer_version"`
	GoalID             string     `json:"goal_id"`
	SpecRevision       uint64     `json:"spec_revision"`
	SuiteID            string     `json:"suite_id"`
	SuiteRevision      string     `json:"suite_revision"`
	SubjectID          string     `json:"subject_id"`
	TaskID             string     `json:"task_id"`
	HandlingID         string     `json:"handling_id"`
	ActorID            string     `json:"actor_id"`
	ActorVersion       string     `json:"actor_version"`
	SourceGoalRevision string     `json:"source_goal_revision"`
	ObservationKey     string     `json:"observation_key"`
	Routes             []askRoute `json:"routes,omitempty"`
}

type askTarget struct {
	Layer string `json:"layer"`
	ID    string `json:"id"`
}

type askRoute struct {
	askTarget
	Handoff *handoffRecipient `json:"handoff,omitempty"`
}

type gatewayAskFeedback struct {
	path        string
	digest      [32]byte
	key         [32]byte
	binding     askBinding
	identity    feedback.HostIdentity
	sourceProof string
	authorizer  *GoalAuthorizer
}

func openGatewayAskFeedback(path string, a *GoalAuthorizer, goal goalbook.Goal) (*gatewayAskFeedback, error) {
	if filepath.Clean(path) != path || feedback.ValidateHostPrivateDirectory(filepath.Dir(path),
		feedback.HostIdentity{ProjectRoot: a.snap.WorkspaceDir}) != nil {
		return nil, askBindingDenied()
	}
	raw, err := interactionbridge.ReadPrivateRegularFile(path, 16<<10, askBindingLabel)
	if err != nil {
		return nil, err
	}
	var binding askBinding
	if resourceapi.StrictDecodeJSON(raw, &binding) != nil {
		return nil, askBindingDenied()
	}
	snap := a.snap
	if binding.WorkspaceID != snap.WorkspaceID || binding.ProjectRoot != snap.WorkspaceDir ||
		binding.GoalID != snap.GoalID || binding.SpecRevision != snap.SpecRevision ||
		binding.SuiteID != snap.SuiteID || binding.SuiteRevision != snap.SuiteRevision ||
		binding.SubjectID != a.subjectID || binding.SubjectID == defaultSubjectID ||
		binding.HandlingID == "" || binding.ActorID == "" || binding.ActorVersion == "" || binding.SourceGoalRevision == "" ||
		binding.ProjectID == "" || binding.PermissionScope == "" || binding.ScorerVersion == "" || !binding.matchesTask(goal) {
		return nil, askBindingDenied()
	}
	identity := feedback.HostIdentity{
		WorkspaceID: binding.WorkspaceID, ProjectID: binding.ProjectID, ProjectRoot: binding.ProjectRoot,
		ReadRoots: binding.ReadRoots, PermissionScope: binding.PermissionScope, ScorerVersion: binding.ScorerVersion,
	}
	if feedback.ValidateHostPrivateDirectory(filepath.Dir(path), identity) != nil {
		return nil, askBindingDenied()
	}
	key, err := hex.DecodeString(binding.ObservationKey)
	if err != nil || len(key) != 32 || [32]byte(key) == ([32]byte{}) {
		return nil, askBindingDenied()
	}
	seen := make(map[askTarget]bool)
	tokens := map[[32]byte]bool{a.tokenDigest: true}
	for _, route := range binding.Routes {
		if (route.Layer != "L2" && route.Layer != "L3" && route.Layer != "L4") ||
			route.ID == "" || len(route.ID) > 256 || seen[route.askTarget] {
			return nil, askBindingDenied()
		}
		seen[route.askTarget] = true
		if recipient := route.Handoff; recipient != nil {
			token, err := hex.DecodeString(recipient.TokenSHA256)
			if err != nil || len(token) != 32 || tokens[[32]byte(token)] ||
				recipient.ActorID == "" || recipient.ActorVersion == "" || recipient.MaxRemainingSteps < 0 {
				return nil, askBindingDenied()
			}
			recipient.tokenDigest = [32]byte(token)
			tokens[recipient.tokenDigest] = true
		}
	}
	source := feedback.AskSourceProof(binding.HandlingID, binding.TaskID, binding.ActorID, binding.ActorVersion, binding.SourceGoalRevision)
	scope, _ := json.Marshal([6]string{binding.WorkspaceID, binding.ProjectID, binding.PermissionScope, binding.ScorerVersion, binding.GoalID, source})
	digest := hmac.New(sha256.New, key)
	digest.Write(scope)
	return &gatewayAskFeedback{
		path: path, digest: sha256.Sum256(raw),
		key:     [32]byte(digest.Sum(nil)),
		binding: binding, identity: identity, sourceProof: source, authorizer: a,
	}, nil
}

func (b askBinding) matchesTask(goal goalbook.Goal) bool {
	link, ok := goal.ActiveTaskLink()
	return ok && b.TaskID != "" && link.TaskID == b.TaskID
}

func askBindingDenied() error {
	return resourceapi.NewProblem("AccessDenied", "当前咨询宿主绑定无效或未获授权。")
}

func (g *gatewayAskFeedback) verify(ctx context.Context) error {
	if feedback.ValidateHostPrivateDirectory(filepath.Dir(g.path), g.identity) != nil {
		return askBindingDenied()
	}
	raw, err := interactionbridge.ReadPrivateRegularFile(g.path, 16<<10, askBindingLabel)
	if err != nil || sha256.Sum256(raw) != g.digest {
		return askBindingDenied()
	}
	grant, err := feedback.LookupHost(ctx, g.identity)
	if err != nil || !grant.Collect {
		return askBindingDenied()
	}
	return nil
}

func (g *gatewayAskFeedback) record(ctx context.Context, event resourceapi.AskActivity) error {
	if event.WorkspaceID != g.binding.WorkspaceID || event.From != g.binding.SubjectID {
		return askBindingDenied()
	}
	if err := g.verify(ctx); err != nil {
		return err
	}
	id := "ask-" + rand.Text()
	evidence := id
	if event.Phase == "sent" || event.Phase == "answered" || event.Phase == "declined" {
		id = "ask-" + event.Phase + "-" + event.CommandID
		evidence = "side-talk-" + event.CommandID
	}
	return feedback.RecordHost(ctx, g.identity, feedback.Fact{
		EventID: id, EvidenceID: evidence, At: event.OccurredAt,
		Ask: &feedback.Ask{HandlingID: g.binding.HandlingID, Tool: event.Tool,
			TargetRef: event.TargetRef, CommandID: event.CommandID, Phase: event.Phase, SourceProof: g.sourceProof},
	})
}

func (g *gatewayAskFeedback) resolve(_ context.Context, from resourceapi.Binding, layer, to string) (resourceapi.AskDispatch, error) {
	target := askTarget{Layer: layer, ID: to}
	if from.SubjectID != g.binding.SubjectID || from.Caller.WorkspaceID != g.binding.WorkspaceID ||
		from.GoalID != g.binding.GoalID || !slices.ContainsFunc(g.binding.Routes, func(r askRoute) bool { return r.askTarget == target }) {
		return nil, askBindingDenied()
	}
	return func(ctx context.Context, in resourceapi.AskUserInput) (*resourceapi.AskUserOutput, error) {
		fresh, goal, err := g.authorizer.verifyLive(ctx)
		if err != nil {
			return nil, err
		}
		if !sameLockedBinding(from, fresh) || !g.binding.matchesTask(goal) {
			return nil, askBindingDenied()
		}
		if err := g.verify(ctx); err != nil {
			return nil, err
		}
		return g.exchangeSideTalk(ctx, target, in)
	}, nil
}
