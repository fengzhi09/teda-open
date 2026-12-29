package backend

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"time"

	"teda/internal/filelock"
	"teda/internal/l3model"
	"teda/internal/professioneval"
	"teda/internal/uiprotocol"
)

// One serial queue slot per service. A durable initial receipt also prevents a
// lost response or a process restart from submitting the same command twice.
type professionJobs struct {
	mu     sync.Mutex
	wg     sync.WaitGroup
	closed bool
	runID  string
	dir    string
	cancel context.CancelFunc
}

func (j *professionJobs) close() {
	j.mu.Lock()
	j.closed = true
	if j.cancel != nil {
		j.cancel()
	}
	j.mu.Unlock()
	j.wg.Wait()
}

// The dispatcher checks the registered project, user, goal and revision before
// entering this function. No operation here may mutate the profession catalog.
func (s *Service) professionEvaluations(ctx context.Context, dir string, args uiprotocol.ProfessionArgs, selected uiprotocol.ProfessionVersion, text string) ([]uiprotocol.ProfessionEvaluation, *uiprotocol.Problem) {
	j := &s.professionJobs
	j.mu.Lock()
	defer j.mu.Unlock()
	if args.Action == "evaluate" || args.Action == "cancel" {
		if !args.Confirmed || args.CommandID == "" || ctx.Err() != nil || j.closed || dir == "" {
			return nil, problem(uiprotocol.CodeInvalidState, "请重新核对目标并明确确认本次评测操作。", false)
		}
		if args.Action == "cancel" {
			if j.cancel == nil || j.dir != dir || j.runID != args.RunID {
				return nil, problem(uiprotocol.CodeConflict, "原评测已结束或已变更，请重新读取。", false)
			}
			j.cancel()
		} else if prob := s.beginProfessionEvaluation(ctx, dir, args, selected, text); prob != nil {
			return nil, prob
		}
	}
	return j.history(dir)
}

func (s *Service) beginProfessionEvaluation(request context.Context, dir string, args uiprotocol.ProfessionArgs, version uiprotocol.ProfessionVersion, text string) *uiprotocol.Problem {
	j := &s.professionJobs
	binding, ok := request.Value(webProjectReadBindingKey{}).(webProjectReadBinding)
	if !ok || !binding.active() {
		return problem(uiprotocol.CodeAccessDenied, "工程会话已失效。", false)
	}
	model, ok := s.professionModel()
	if !ok {
		return problem(uiprotocol.CodeCapabilityUnavailable, "请先配置本机回环地址的独立 L3 模型。", false)
	}
	if version.PackageID != args.PackageID || version.SHA256 != args.SHA256 || text == "" || professionSHA(text) != version.SHA256 {
		return professionStoreProblem()
	}
	rows, digest, err := professioneval.Freeze(args.Suite, args.Cases)
	if err != nil {
		return problem(uiprotocol.CodeInvalidArgument, err.Error(), false)
	}
	for _, c := range rows {
		if sanitizeChatHistoryText(c.ID) != c.ID || sanitizeChatHistoryText(c.Input) != c.Input || sanitizeChatHistoryText(c.Expected) != c.Expected {
			return problem(uiprotocol.CodeInvalidArgument, "请移除试题中的敏感内容和控制字符。", false)
		}
	}
	started := time.Now()
	r := uiprotocol.ProfessionEvaluation{
		RunID: shortHash("eval-", dir+"\x00"+args.CommandID, 16), Version: version,
		Suite: args.Suite, Model: model.Model, SampleSHA256: digest, Cases: rows,
		Status: "running", TotalCalls: len(rows) * 2, StartedAt: started.UTC().Format(time.RFC3339Nano),
	}
	if old, _, err := readProfessionEvaluation(dir, r.RunID); err == nil {
		if old.SampleSHA256 != digest || old.Model != model.Model || old.Version != version || old.Suite != args.Suite {
			return problem(uiprotocol.CodeConflict, "该命令已用于另一份评测。", false)
		}
		return nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return professionStoreProblem()
	}
	if j.cancel != nil {
		return problem(uiprotocol.CodeBusy, "本机正在评测其他职业包，请等待本次完成。", true)
	}
	// The goal catalog lock serializes admission. Keep this independent lease
	// until the last model callback, also across concurrent backend instances.
	lease, err := openEvaluationLease(dir, os.O_CREATE|os.O_RDWR)
	if err != nil {
		return professionStoreProblem()
	}
	if err := filelock.TryLockExclusive(lease); err != nil {
		lease.Close()
		return problem(uiprotocol.CodeBusy, "当前目标已有评测在运行，请刷新查看。", true)
	}
	if err := writeChatHistoryAtomic(dir, "evaluation.owner", []byte(r.RunID)); err != nil {
		lease.Close()
		return professionStoreProblem()
	}
	if err := writeProfessionEvaluation(dir, r); err != nil {
		lease.Close()
		return professionStoreProblem()
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	j.runID, j.dir, j.cancel = r.RunID, dir, cancel
	j.wg.Add(1)
	go func() {
		defer j.wg.Done()
		defer cancel()
		expected := l3model.Config{Mode: l3model.ModeIndependent, Model: model}
		schema := professioneval.Schema(r.Suite)
		revoked := false
		call := func(ctx context.Context, messages []l3model.Message) (l3model.ChatResult, error) {
			current, err := readProfessionText(filepath.Dir(dir), version)
			if err != nil || current != text || !binding.active() || s.guardGoalNotTrashed(args.GoalID) != nil {
				revoked = true
				cancel()
				return l3model.ChatResult{}, os.ErrPermission
			}
			var res l3model.ChatResult
			if schema == nil {
				res, err = s.chat.StreamProjectPlan(ctx, expected, messages)
			} else {
				res, err = s.chat.CompletePinnedStructured(ctx, expected, messages, "profession_eval", schema, 128)
			}
			if sanitizeChatHistoryText(res.Content) != res.Content {
				return l3model.ChatResult{Usage: res.Usage}, errors.New("评测答复无法安全展示")
			}
			return res, err
		}
		err := professioneval.Compare(ctx, &r, text, call, func() error {
			j.mu.Lock()
			defer j.mu.Unlock()
			r.ElapsedMS = time.Since(started).Milliseconds()
			return writeProfessionEvaluation(dir, r)
		})
		j.mu.Lock()
		defer j.mu.Unlock()
		defer lease.Close()
		r.Status = "completed"
		switch {
		case revoked:
			r.Status, r.Reason = "interrupted", "评测会话、目标或原始版本已失效。"
		case j.closed:
			r.Status, r.Reason = "interrupted", "服务关闭，未完成的题不计分。"
		case errors.Is(ctx.Err(), context.Canceled):
			r.Status, r.Reason = "cancelled", "已取消，未完成的题不计分。"
		case ctx.Err() != nil:
			r.Status, r.Reason = "interrupted", "评测达到总时限，未完成的题不计分。"
		case err != nil:
			r.Status, r.Reason = "interrupted", "进度无法保存，已停止评测。"
		}
		for i := range r.Cases {
			if r.Cases[i].Change == "pending" {
				r.Cases[i].Change = "inconclusive"
			}
		}
		r.FinishedAt, r.ElapsedMS = time.Now().UTC().Format(time.RFC3339Nano), time.Since(started).Milliseconds()
		if err := writeProfessionEvaluation(dir, r); err != nil && s.logger != nil {
			s.logger.Warn("职业包评测尾项未能保存，保留最近一次进度")
		}
		j.dir, j.runID, j.cancel = "", "", nil
	}()
	return nil
}
