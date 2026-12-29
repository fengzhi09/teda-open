package execution

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/caelis-labs/acp-go-sdk"

	"teda/internal/boxlite"
	"teda/internal/runmodel"
)

const BoxLiteImagePrefix = boxlite.ImagePrefix

type BoxLiteProfile struct {
	Agent       string
	Digest      string
	OpenGateway func(context.Context, runmodel.RunSpec) (boxlite.Forward, map[string]string, error)
	OpenMCP     func(context.Context, runmodel.RunSpec, func(context.Context) error) (*BoxLiteResources, error)
}

type BoxLiteConfig struct {
	Runner   *boxlite.Runner
	Records  string
	Budget   runmodel.TreeBudget
	Profiles map[string]BoxLiteProfile
	Owns     func(runmodel.RunIdentity) bool
}

type boxliteRecord struct {
	Identity       runmodel.RunIdentity
	Command        runmodel.CommandID
	Runtime        string
	Report         boxlite.Report
	Closed         bool
	DispatchStatus runmodel.DispatchStatus `json:",omitempty"`
	Published      bool                    `json:",omitempty"`
	Publication    *boxlitePublication     `json:",omitempty"`
}

func (c *BoxLiteConfig) recordPath(id runmodel.RunIdentity) string {
	key := id.Container
	if id.Dispatch == runmodel.DispatchFor(id.Task, id.Run, "plan") {
		key += ":plan"
	}
	name := sha256.Sum256([]byte(key))
	return filepath.Join(c.Records, hex.EncodeToString(name[:])+".json")
}

func (c *BoxLiteConfig) record(id runmodel.RunIdentity) (boxliteRecord, error) {
	var record boxliteRecord
	body, err := os.ReadFile(c.recordPath(id))
	if err != nil {
		return record, err
	}
	if len(body) > 16<<10 || json.Unmarshal(body, &record) != nil || !sameRunIdentity(record.Identity, id) {
		return boxliteRecord{}, ErrNotOwned
	}
	return record, nil
}

func (c *BoxLiteConfig) owns(id runmodel.RunIdentity) bool {
	if c.Owns != nil && c.Owns(id) {
		return true
	}
	_, err := os.Lstat(c.recordPath(id))
	return !errors.Is(err, os.ErrNotExist)
}

func (c *BoxLiteConfig) create(record boxliteRecord) error {
	if err := os.MkdirAll(c.Records, 0o700); err != nil {
		return err
	}
	path := c.recordPath(record.Identity)
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	if err := errors.Join(json.NewEncoder(file).Encode(record), file.Sync(), file.Close()); err != nil {
		return err
	}
	return syncBoxLiteRecords(c.Records)
}

func (c *BoxLiteConfig) save(record boxliteRecord) error {
	file, err := os.CreateTemp(c.Records, ".boxlite-")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	if err := errors.Join(json.NewEncoder(file).Encode(record), file.Sync(), file.Close()); err != nil {
		return err
	}
	if err := os.Rename(file.Name(), c.recordPath(record.Identity)); err != nil {
		return err
	}
	return syncBoxLiteRecords(c.Records)
}

func syncBoxLiteRecords(path string) error {
	dir, err := os.Open(path)
	if err != nil {
		return err
	}
	return errors.Join(dir.Sync(), dir.Close())
}

func (c *BoxLiteConfig) observe(id runmodel.RunIdentity) (runmodel.Observation, error) {
	result := runmodel.Observation{Identity: id, State: runmodel.ObservedUnknown, At: time.Now()}
	record, err := c.record(id)
	switch {
	case errors.Is(err, os.ErrNotExist):
		result.State = runmodel.ObservedMissing
		result.Detail = "执行管理进程尚未受理委托"
	case err != nil:
		return result, err
	case record.Closed || record.Report.Removed && record.Publication.exchanged():
		result.State = runmodel.ObservedTerminated
		plan := record.Identity.Dispatch == runmodel.DispatchFor(id.Task, id.Run, "plan")
		if record.Identity.Dispatch != "" && (!record.Closed || record.DispatchStatus == runmodel.DispatchReported && (record.Published || plan)) {
			result.Dispatch = &runmodel.DispatchReceipt{ID: record.Identity.Dispatch, Status: runmodel.DispatchReported}
		}
		result.Detail = "已核实 BoxLite 写入者停止且实例已回收"
		if record.Report.ExitCode != nil {
			result.ExitCode = *record.Report.ExitCode
		}
	default:
		result.Detail = "原 BoxLite 委托仍需核对"
	}
	return result, nil
}

func (e *Executor) executeBoxLite(ctx context.Context, spec runmodel.RunSpec, obs runmodel.Observer, out runmodel.ExecutionOutcome, opts execOptions, st *runState, deadlineAt *time.Time) (runmodel.ExecutionOutcome, error) {
	cfg := e.cfg.BoxLite
	if cfg == nil || cfg.Runner == nil {
		return out, fmt.Errorf("%w: BoxLite 尚未登记", ErrCapabilityUnavailable)
	}
	profile, registered := cfg.Profiles[spec.Spec.Runtime.Ref]
	if !registered || profile.Digest != spec.Spec.Runtime.Digest || profile.OpenGateway == nil ||
		spec.Spec.Runtime.Network || len(spec.Spec.Runtime.CredentialEnvNames) != 0 {
		return out, fmt.Errorf("%w: BoxLite 档位或宿主模型转发授权未就绪", ErrCapabilityUnavailable)
	}

	work, err := validateMountRoot(spec.Spec.Workspace.Root)
	if err != nil {
		return out, err
	}
	refs := make([]string, 0, len(spec.Spec.Workspace.ReadOnly))
	for _, ref := range spec.Spec.Workspace.ReadOnly {
		path, err := validateMountRoot(ref)
		if err != nil {
			return out, err
		}
		refs = append(refs, path)
	}
	forward, secrets, err := profile.OpenGateway(ctx, spec)
	if err != nil {
		return out, err
	}
	var resources *BoxLiteResources
	if profile.OpenMCP != nil && !opts.planMode {
		resources, err = profile.OpenMCP(ctx, spec, boxLiteRunGrantCheck(obs, spec))
		if err != nil {
			return out, err
		}
	}
	network := "Network: approved host model route only."
	if resources != nil {
		defer resources.Close()
		var stop func()
		ctx, forward, stop = bindBoxLiteResources(ctx, forward, resources)
		defer stop()
		network = "Network: approved host model route and assigned read-only MCP resources."
	}
	red := newRedactor(secrets)
	st.subagents.ensureBinding(spec, out.Identity.Container, deadlineAt, red.redact)
	phase := "execute"
	var prompt string
	var candidate string
	retainPublication := false
	textLimit := e.cfg.EventTextLimit
	if opts.planMode {
		phase = "plan"
		prompt = opts.rawPrompt
		textLimit = max(textLimit, planEventTextLimit)
	} else {
		prompt = buildBoxLiteExecutionPrompt(ctx, spec, profile.Agent, network)
		stage, err := os.MkdirTemp(filepath.Dir(work), ".boxlite-export-")
		if err != nil {
			return out, err
		}
		defer func() {
			if !retainPublication {
				_ = os.RemoveAll(stage)
			}
		}()
		candidate = filepath.Join(stage, "candidate")
	}
	if err := ctx.Err(); err != nil {
		return out, err
	}

	record := boxliteRecord{Identity: out.Identity, Command: spec.Command, Runtime: profile.Digest}
	if err := cfg.create(record); err != nil {
		return out, fmt.Errorf("execution: 无法登记唯一 BoxLite 委托: %w", err)
	}
	proj := &projector{
		spec: spec, obs: obs, redact: red.redact, textLimit: textLimit, totalLimit: e.cfg.NotificationTextLimit,
		strictBudget: opts.planMode, phase: phase, subagents: st.subagents,
		onError: st.cancel,
	}
	proj.emitDispatch(runmodel.EventRunStarted, 0, "启动受管 BoxLite 委托", runmodel.DispatchAccepted)
	if err := ctx.Err(); err != nil {
		record.Closed = true
		return out, errors.Join(context.Cause(ctx), cfg.save(record))
	}
	hash := sha256.Sum256([]byte(out.Identity.Container))
	endMCPObservation := st.beginL2MCPObservation(ctx, opts.planMode, resources)
	report, runErr := cfg.Runner.Run(ctx, boxlite.Turn{
		Name: "teda-" + hex.EncodeToString(hash[:16]), Agent: profile.Agent, Prompt: prompt,
		Workspace: work, ReadOnly: refs, Candidate: candidate, TreeBudget: cfg.Budget,
		Timeout: time.Hour, Forward: trackBoxLiteModelCalls(forward, obs, spec, phase, st.cancel), MCP: resources != nil,
		OnEvent: func(raw json.RawMessage) {
			if proj.acpxEvent(raw) {
				endMCPObservation()
			}
		},
	})
	endMCPObservation()
	proj.finish()
	out.Identity.Session = report.SessionID
	record.Identity.Session = report.SessionID
	record.Report = report
	record.DispatchStatus = runmodel.DispatchUnknown
	reported := runErr == nil && ctx.Err() == nil && report.StopReason == "end_turn" &&
		report.SessionID != "" && report.SessionID == st.subagents.rootSession() && !proj.unresolvedTools()
	settle := func() error {
		if !report.Removed {
			out.Detail = "BoxLite 回收状态待核对"
			return errors.Join(red.redactErr(runErr), fmt.Errorf("%w: %s", ErrCleanupUnconfirmed, out.Detail))
		}
		if ctx.Err() != nil {
			out.Status, out.EndReason = runmodel.StatusStopped, "stop"
			if errors.Is(context.Cause(ctx), errBoxLiteResourceRevoked) {
				out.Detail = errBoxLiteResourceRevoked.Error()
			}
			return nil
		}
		if runErr != nil {
			return red.redactErr(runErr)
		}
		if report.StopReason != "end_turn" {
			out.EndReason = report.StopReason
			return nil
		}
		if !reported {
			return fmt.Errorf("%w: BoxLite 委托结束回执缺少原会话或工具结果", ErrProtocol)
		}
		if resources != nil && resources.Check(ctx) != nil {
			return errBoxLiteResourceRevoked
		}
		if candidate != "" {
			publication, err := prepareBoxLitePublication(work, candidate)
			if err != nil {
				return err
			}
			record.Publication = publication
			if err := cfg.save(record); err != nil {
				return fmt.Errorf("execution: 无法持久化 BoxLite 发布准备记录: %w", err)
			}
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := publishBoxLiteCandidate(work, candidate); err != nil {
				return err
			}
			retainPublication = true
			if err := errors.Join(syncBoxLiteRecords(filepath.Dir(work)), syncBoxLiteRecords(filepath.Dir(candidate))); err != nil {
				return err
			}
			record.Published = true
		}
		return nil
	}
	if report.ExitCode != nil {
		out.ExitCode = *report.ExitCode
	}
	settleErr := settle()
	if retainPublication && settleErr != nil {
		return out, settleErr
	}
	record.Closed = report.Removed
	record.Publication = nil
	if settleErr == nil && reported && out.Status != runmodel.StatusStopped {
		record.DispatchStatus = runmodel.DispatchReported
	}
	if err := cfg.save(record); err != nil {
		return out, errors.Join(settleErr, fmt.Errorf("execution: 无法持久化 BoxLite 核对结果: %w", err))
	}
	retainPublication = false
	if settleErr != nil || out.Status == runmodel.StatusStopped || report.StopReason != "end_turn" {
		return out, settleErr
	}
	out.Status, out.EndReason = runmodel.StatusClaimedComplete, "end_turn"
	out.Detail = "BoxLite 实例已回收，acpx 首轮已结束"
	proj.emitDispatch(runmodel.EventRunEnded, out.ExitCode, out.Detail, record.DispatchStatus)
	return out, nil
}

func buildBoxLiteExecutionPrompt(ctx context.Context, spec runmodel.RunSpec, agent, network string) string {
	inputs := "/teda/read"
	if agent == "mcode" {
		inputs = ""
	}
	prompt := buildScopedPrompt(ctx, spec, "/teda/work", inputs, network)
	prompt += "\nBoxLite 本轮只在隔离副本内修改获准文件，并用已获准的本地检查自测。" +
		"不要尝试启动浏览器、桌面或服务，不要访问网络、调用宿主工具或请求附加工具授权。" +
		"保留依赖这些能力的原始验收要求，把它们列为交付后用户体验或独立验收的待核验项。\n"
	if agent == "mcode" {
		prompt += "本轮 mcode 用 run_code 原生的 tools.read 和 tools.write 读写获准文件，可在 run_code 内做数据运算、文本与 JSON 检查。" +
			"已列出的获准目标文件直接用工作目录内的相对路径操作。无须用 glob 或列目录来确认这些路径。不要枚举工作副本外的目录、父目录、环境或资源库。" +
			"不要调用 shell 或启动 Node.js、Python 等外部进程自测。node --check 和 node --eval 也属于外部进程，不要通过其他工具绕行。需要这些能力的检查交独立验收。\n"
	}
	return prompt + "完成本轮改动和可做的本地自测，报告结果后结束。\n"
}

func (p *projector) acpxEvent(raw json.RawMessage) (finished bool) {
	var frame struct {
		Method string
		Params json.RawMessage
		Result struct {
			SessionID  string `json:"sessionId"`
			StopReason string `json:"stopReason"`
		}
	}
	if json.Unmarshal(raw, &frame) != nil {
		return false
	}
	if frame.Result.SessionID != "" && p.subagents.rootSession() == "" {
		p.publishRoot(frame.Result.SessionID)
	}
	if frame.Method == "session/update" {
		var update acp.SessionNotification
		if json.Unmarshal(frame.Params, &update) == nil {
			p.sessionUpdate(update)
		}
	}
	return frame.Result.StopReason != ""
}
