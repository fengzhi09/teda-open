package governance

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"

	"teda/internal/experience"
	"teda/internal/filelock"
)

func (s Store) skillCandidateDir(key string) string {
	return filepath.Join(s.dir, skillCandidatesDir, "experience-"+Digest([]byte(key))[:48])
}

func (s Store) boundSkillWatch() (*WatchStatus, error) {
	status, err := s.WatchStatus()
	if err != nil {
		return nil, err
	}
	if !idPattern.MatchString(status.Scope.Workspace) || !idPattern.MatchString(status.Scope.Project) ||
		!isDigest(status.ProjectBinding) || !isDigest(status.Scope.Model) {
		return nil, errors.New("监测目录缺少已登记的工程绑定")
	}
	return status, nil
}

func (w *WatchStatus) skillSource(key, evidence string) string {
	parts := []string{
		"teda.governance.skill@1", w.Scope.Workspace, w.Scope.Project, w.ProjectBinding,
		w.ActivatedAt.Format(time.RFC3339Nano), key, evidence,
	}
	return "sha256:" + Digest([]byte(strings.Join(parts, "\x00")))
}

func (s Store) checkSkillCandidate(status *WatchStatus, key string, task *WatchTask) (experience.CandidateFiles, error) {
	if task == nil || task.Candidate == nil || task.Experience != PrivateCandidate ||
		!idPattern.MatchString(task.Completion.TaskID) || !idPattern.MatchString(task.Completion.Run) ||
		key != task.Completion.TaskID+"/"+task.Completion.Run || task.Completion.Stage != "succeeded" ||
		task.Completion.Revision == 0 {
		return experience.CandidateFiles{}, errors.New("监测任务与私有 Skill 候选绑定不符")
	}
	parent := filepath.Join(s.dir, skillCandidatesDir)
	info, err := os.Lstat(parent)
	if err != nil || !info.IsDir() || info.Mode().Perm()&0o077 != 0 {
		return experience.CandidateFiles{}, errors.New("Skill 候选必须存放在已绑定的私有候选目录")
	}
	files, err := experience.ReadPrivateCandidate(s.skillCandidateDir(key), task.Evidence)
	if err != nil {
		return experience.CandidateFiles{}, err
	}
	if files.Digest != task.Candidate.Digest || files.WatchSource != task.Candidate.WatchSource ||
		files.WatchSource != "" && files.WatchSource != status.skillSource(key, task.Evidence) {
		return experience.CandidateFiles{}, errors.New("磁盘候选与监测记录摘要不符")
	}
	return files, nil
}

func (s Store) WithdrawSkill(ctx context.Context, digest, operator string) (*WatchTask, error) {
	sum, ok := strings.CutPrefix(digest, "sha256:")
	if !ok || !isDigest(sum) || strings.TrimSpace(operator) == "" {
		return nil, errors.New("撤回需要本机操作者和精确的 sha256: 候选摘要")
	}
	lock, err := filelock.AcquireExclusive(ctx, filepath.Join(s.dir, watchLock))
	if err != nil {
		return nil, err
	}
	defer lock.Close()

	status, err := s.boundSkillWatch()
	if err != nil {
		return nil, err
	}
	var key string
	var target *WatchTask
	for candidateKey, task := range status.Tasks {
		if task == nil || task.Candidate == nil || task.Candidate.Digest != digest {
			continue
		}
		if target != nil {
			return nil, errors.New("候选摘要对应多条监测记录，无法确定撤回目标")
		}
		key, target = candidateKey, task
	}
	if target == nil {
		return nil, errors.New("此监测目录未登记该候选摘要")
	}
	if target.Experience == Withdrawn {
		if target.Withdrawal == nil || target.Withdrawal.Digest != digest || target.Withdrawal.Decision != string(Withdrawn) ||
			target.Withdrawal.At.IsZero() || target.Withdrawal.By == "" {
			return nil, errors.New("原撤回回执与候选摘要不符")
		}
		return target, nil
	}
	if _, err := s.checkSkillCandidate(status, key, target); err != nil {
		return nil, err
	}
	target.Experience = Withdrawn
	target.Withdrawal = &Approval{Decision: string(Withdrawn), Digest: digest, At: time.Now().UTC(), By: operator}
	if err := s.saveWatch(status); err != nil {
		return nil, err
	}
	return target, nil
}

func skillWatchRoot(path string) string {
	for dir := filepath.Dir(path); dir != filepath.Dir(dir); dir = filepath.Dir(dir) {
		if filepath.Base(dir) == skillCandidatesDir {
			return filepath.Dir(dir)
		}
	}
	return ""
}

// GuardSkillPublication keeps a watched proposal bound to its watch state until the caller finishes publishing.
func GuardSkillPublication(ctx context.Context, proposalPath string, proposal experience.Proposal) (func(), error) {
	abs, err := filepath.Abs(proposalPath)
	if err != nil {
		return nil, err
	}
	real, err := filepath.EvalSymlinks(proposalPath)
	if err != nil {
		return nil, err
	}
	real, err = filepath.Abs(real)
	if err != nil {
		return nil, err
	}
	absRoot, root := skillWatchRoot(abs), skillWatchRoot(real)
	if absRoot == "" && root == "" {
		if proposal.WatchSource != "" {
			return nil, errors.New("监测 Skill 候选只能从原登记目录发布")
		}
		return func() {}, nil
	}
	if absRoot == "" || root == "" || filepath.Base(abs) != "proposal.json" {
		return nil, errors.New("监测候选必须通过原目录的 proposal.json 发布")
	}
	realRoot, err := filepath.EvalSymlinks(absRoot)
	if err != nil {
		return nil, err
	}
	rel, err := filepath.Rel(absRoot, abs)
	if err != nil || realRoot != root || filepath.Join(root, rel) != real {
		return nil, errors.New("监测候选路径与原目录不符")
	}
	store, err := Open(root)
	if err != nil {
		return nil, err
	}
	lock, err := filelock.AcquireExclusive(ctx, filepath.Join(store.dir, watchLock))
	if err != nil {
		return nil, err
	}
	if err := store.checkSkillPublication(real, proposal.Digest()); err != nil {
		_ = lock.Close()
		return nil, err
	}
	return func() { _ = lock.Close() }, nil
}

func (s Store) checkSkillPublication(path, digest string) error {
	status, err := s.boundSkillWatch()
	if err != nil {
		return err
	}
	for key, task := range status.Tasks {
		if filepath.Join(s.skillCandidateDir(key), "proposal.json") != path {
			continue
		}
		if task != nil && task.Experience == Withdrawn {
			return errors.New("私有 Skill 候选已撤回，不能发布")
		}
		files, err := s.checkSkillCandidate(status, key, task)
		if err != nil {
			return err
		}
		if files.Digest != digest {
			return errors.New("提交的候选与原目录登记的候选摘要不符")
		}
		return nil
	}
	return errors.New("未找到与原 proposal.json 绑定的监测候选")
}
