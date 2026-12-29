package conversation

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
)

// 进程受管状态常量；用于所有权清单与退出/关闭未确认核对。
const (
	ProcessStateRunning         = "running"
	ProcessStateStopping        = "stopping"
	ProcessStateTerminated      = "terminated"
	ProcessStateStopUnconfirmed = "stop_unconfirmed"
)

// 归属身份核验与拥有者强杀回收保障状态常量；能力未知或未验证时必须如实标明未核实。
const (
	IdentityVerificationVerified   = "verified"
	IdentityVerificationUnverified = "unverified"

	OwnerDeathGuardVerifiedTree    = "verified_tree"
	OwnerDeathGuardVerifiedPGID    = "verified_pgid"
	OwnerDeathGuardDirectChildOnly = "direct_child_only"
	OwnerDeathGuardUnverified      = "unverified"
)

// ErrStopUnconfirmed 表示会话关闭或进程回收未能在有界时间内确认进程组/进程树已彻底退出。
var ErrStopUnconfirmed = errors.New("conversation: 基础 Agent 进程停止未确认")

// procTermGrace 是向受管进程组发送 SIGTERM 后升级到 SIGKILL 前的宽限时间；
// 保持较短以确保退出/关闭时即使子进程忽略 SIGHUP 或捕获 SIGTERM 也能快速回收，测试可临时覆盖。
var procTermGrace = 300 * time.Millisecond

const verifiedProcessGroupStopDetail = "已确认登记的进程组终止，组外后代状态未核实"

// StopReceipt 表示受管范围的停止证据，Detail 说明核实的是进程组还是进程树。
type StopReceipt struct {
	Confirmed bool
	Detail    string
}

// ProcessRecord 是 Owner 受管进程清单中的一条脱敏记录，不含凭据、命令行或私有路径。
// 绝不凭进程名认领或终止外部进程，只按本 Owner 启动并登记的句柄与归属身份核对。
type ProcessRecord struct {
	Handle               string         `json:"handle"`
	ConversationRef      string         `json:"conversation_ref"`
	AgentRef             string         `json:"agent_ref"`
	PID                  int            `json:"pid"`
	PGID                 int            `json:"pgid,omitempty"`
	SupervisorPID        int            `json:"supervisor_pid,omitempty"`
	Backend              string         `json:"backend"`
	GuestBootID          string         `json:"guest_boot_id,omitempty"`
	ModelCalls           int            `json:"model_calls,omitempty"`
	IdentityVerification string         `json:"identity_verification,omitempty"`
	OwnerDeathGuard      string         `json:"owner_death_guard,omitempty"`
	Boundary             BoundaryStatus `json:"boundary"`
	State                string         `json:"state"`
	StartedAt            time.Time      `json:"started_at"`
	EndedAt              time.Time      `json:"ended_at,omitempty"`
	StopConfirmed        bool           `json:"stop_confirmed"`
	Detail               string         `json:"detail,omitempty"`
}

// processGuardMeta 描述一次受管进程启动实际核实的监督器、身份核验与拥有者强杀保障能力。
type processGuardMeta struct {
	SupervisorPID        int
	IdentityVerification string
	OwnerDeathGuard      string
}

// CloseReport 是 Owner.CloseWithReport 返回的进程回收总账，用于向 UI/日志如实上报未确认停止。
type CloseReport struct {
	Confirmed   bool            `json:"confirmed"`
	Unconfirmed []ProcessRecord `json:"unconfirmed,omitempty"`
	Summary     string          `json:"summary,omitempty"`
}

// peerProcess 抽象受管的顾问/基础 Agent 进程后端（宿主进程组/Job Object ）。
type peerProcess interface {
	PID() int
	PGID() int
	Backend() string
	Stdin() io.WriteCloser
	Stdout() io.ReadCloser
	SignalTerminate()
	Terminate(grace, killWait time.Duration) StopReceipt
	ProbeAlive() bool
	ReconcileStop(grace, killWait time.Duration) StopReceipt
	BoundaryMeta() (osVerified bool, backend string)
	GuardMeta() processGuardMeta
}

// ownedWritePipe 持有独立 os.Pipe 写端，提供并发安全的幂等关闭。
type ownedWritePipe struct {
	f    *os.File
	once sync.Once
	err  error
}

func newOwnedWritePipe(f *os.File) *ownedWritePipe { return &ownedWritePipe{f: f} }

func (p *ownedWritePipe) Write(b []byte) (int, error) { return p.f.Write(b) }

func (p *ownedWritePipe) Close() error {
	p.once.Do(func() { p.err = p.f.Close() })
	return p.err
}

// ownedReadPipe 持有独立 os.Pipe 读端，脱离 cmd.Wait() 自动关闭生命周期，消除与 SDK 并发读竞态。
type ownedReadPipe struct {
	f    *os.File
	once sync.Once
	err  error
}

func newOwnedReadPipe(f *os.File) *ownedReadPipe { return &ownedReadPipe{f: f} }

func (p *ownedReadPipe) Read(b []byte) (int, error) { return p.f.Read(b) }

func (p *ownedReadPipe) Close() error {
	p.once.Do(func() { p.err = p.f.Close() })
	return p.err
}

// hostPeerProcess 托管运行在宿主上的独立进程组（Unix）、监督器子进程树（Linux/Unix helper）或 Job Object（Windows）进程树。
type hostPeerProcess struct {
	cmd      *exec.Cmd
	pid      int
	guard    *platformProcGuard
	stdin    *ownedWritePipe
	stdout   *ownedReadPipe
	mainDone chan struct{}

	supervised        bool
	ctrlMu            sync.Mutex
	ctrlW             *os.File
	childVerifyGuard  *platformProcGuard
	supervisedPGID    int
	supervisedBackend string
	supervisedMeta    processGuardMeta

	termMu      sync.Mutex
	mu          sync.Mutex
	waitErr     error
	mainExited  bool
	reapedClean atomic.Bool
	lastReceipt *StopReceipt
}

func startHostPeerProcessWithHelper(
	ctx context.Context,
	helperCfg ProcGuardHelperConfig,
	program string,
	args []string,
	dir string,
	env []string,
) (*hostPeerProcess, error) {
	if helperCfg.Executable != "" {
		return startSupervisedHostPeerProcess(ctx, helperCfg, program, args, dir, env)
	}
	return startHostPeerProcess(ctx, program, args, dir, env)
}

func startHostPeerProcess(ctx context.Context, program string, args []string, dir string, env []string) (*hostPeerProcess, error) {
	stdinR, stdinW, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	stdoutR, stdoutW, err := os.Pipe()
	if err != nil {
		_ = stdinR.Close()
		_ = stdinW.Close()
		return nil, err
	}

	cmd := exec.Command(program, args...)
	cmd.Dir = dir
	cmd.Env = env
	cmd.Stdin = stdinR
	cmd.Stdout = stdoutW
	cmd.Stderr = io.Discard
	prepareHostCmd(cmd)

	if err := cmd.Start(); err != nil {
		_ = stdinR.Close()
		_ = stdinW.Close()
		_ = stdoutR.Close()
		_ = stdoutW.Close()
		return nil, err
	}
	// 子进程已继承读/写端；父进程立即关闭不需要的另一端，确保 EOF 语义精确。
	_ = stdinR.Close()
	_ = stdoutW.Close()

	guard := attachPlatformProcGuard(cmd)
	p := &hostPeerProcess{
		cmd:      cmd,
		pid:      cmd.Process.Pid,
		guard:    guard,
		stdin:    newOwnedWritePipe(stdinW),
		stdout:   newOwnedReadPipe(stdoutR),
		mainDone: make(chan struct{}),
	}

	go func() {
		p.guard.waitMainBeforeReap()
		err := cmd.Wait()
		p.guard.onMainReaped()
		p.mu.Lock()
		p.waitErr = err
		p.mainExited = true
		p.mu.Unlock()
		close(p.mainDone)
		// 包装进程（如 node 适配器）或父进程自行退出后，立即核对并清理同进程组/Job 内残留后代，
		// 防止孤儿孙进程存活或继续持有管道写端阻塞 EOF。
		p.reapOrphanDescendants()
	}()

	// ctx 结束时立即异步向整个受管进程组/Job 发出终止信号，不单独调用 cmd.Process.Kill()。
	if ctx != nil {
		go func() {
			select {
			case <-p.mainDone:
			case <-ctx.Done():
				p.SignalTerminate()
			}
		}()
	}

	return p, nil
}

func (p *hostPeerProcess) PID() int { return p.pid }
func (p *hostPeerProcess) PGID() int {
	if p.supervised {
		return p.supervisedPGID
	}
	return p.guard.pgidValue()
}
func (p *hostPeerProcess) Backend() string {
	if p.supervised && p.supervisedBackend != "" {
		return p.supervisedBackend
	}
	return p.guard.backendName()
}
func (p *hostPeerProcess) Stdin() io.WriteCloser        { return p.stdin }
func (p *hostPeerProcess) Stdout() io.ReadCloser        { return p.stdout }
func (p *hostPeerProcess) BoundaryMeta() (bool, string) { return false, "" }
func (p *hostPeerProcess) GuardMeta() processGuardMeta {
	if p.supervised {
		return p.supervisedMeta
	}
	return p.guard.guardMeta()
}

func (p *hostPeerProcess) sendCtrlCmd(cmd procGuardCtrlCmd, closeAfter bool) {
	p.ctrlMu.Lock()
	defer p.ctrlMu.Unlock()
	if p.ctrlW == nil {
		return
	}
	if data, err := json.Marshal(cmd); err == nil {
		_, _ = p.ctrlW.Write(append(data, '\n'))
	}
	if closeAfter {
		_ = p.ctrlW.Close()
		p.ctrlW = nil
	}
}

func (p *hostPeerProcess) closeCtrlPipe() {
	p.ctrlMu.Lock()
	defer p.ctrlMu.Unlock()
	if p.ctrlW != nil {
		_ = p.ctrlW.Close()
		p.ctrlW = nil
	}
}

func (p *hostPeerProcess) releaseAll() {
	p.closeCtrlPipe()
	p.guard.release()
	if p.childVerifyGuard != nil {
		p.childVerifyGuard.release()
	}
}

func (p *hostPeerProcess) supervisedWaitUnconfirmed() bool {
	p.mu.Lock()
	err := p.waitErr
	p.mu.Unlock()
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) && exitErr.ExitCode() == ProcGuardHelperExitUnconfirmed {
		return true
	}
	return false
}

func (p *hostPeerProcess) supervisedCleanAfterMainExit() bool {
	if p.supervisedWaitUnconfirmed() {
		return false
	}
	if p.supervisedMeta.OwnerDeathGuard == OwnerDeathGuardUnverified && !p.guard.canConfirmCleanExit() {
		return false
	}
	if p.guard.isGroupAlive(true) {
		return false
	}
	if p.childVerifyGuard != nil && p.childVerifyGuard.isGroupAlive(true) {
		return false
	}
	return true
}

func (p *hostPeerProcess) confirmedStopDetail() string {
	if p.supervised {
		p.mu.Lock()
		cleanSupervisorExit := p.mainExited && p.waitErr == nil
		p.mu.Unlock()
		if cleanSupervisorExit && p.supervisedMeta.OwnerDeathGuard == OwnerDeathGuardVerifiedTree {
			return "受管监督器已确认进程树与后代全部终止"
		}
		return verifiedProcessGroupStopDetail
	}
	if p.guard.guardMeta().OwnerDeathGuard == OwnerDeathGuardVerifiedTree {
		return "进程树已通过 Windows Job Object 确认终止"
	}
	return verifiedProcessGroupStopDetail
}

func (p *hostPeerProcess) SignalTerminate() {
	if p.reapedClean.Load() {
		return
	}
	_ = p.stdin.Close()
	if p.supervised {
		p.sendCtrlCmd(procGuardCtrlCmd{Action: "soft"}, false)
		return
	}
	p.guard.signalSoft()
}

func (p *hostPeerProcess) reapOrphanDescendants() {
	if p.reapedClean.Load() {
		return
	}
	// 仅在尚未主动 Terminate 时快速清扫包装进程早退遗留的同组后代。
	if !p.termMu.TryLock() {
		return
	}
	defer p.termMu.Unlock()
	if p.reapedClean.Load() {
		return
	}
	if p.supervised {
		if p.supervisedCleanAfterMainExit() {
			p.reapedClean.Store(true)
			p.releaseAll()
			return
		}
	} else if p.guard.canConfirmCleanExit() && !p.guard.isGroupAlive(true) {
		p.reapedClean.Store(true)
		p.releaseAll()
		return
	}
	grace := procTermGrace
	if grace <= 0 {
		grace = 300 * time.Millisecond
	}
	killWait := joinTimeout
	if killWait <= 0 {
		killWait = 3 * time.Second
	}
	confirmed, detail := p.terminateTreeLocked(grace, killWait)
	if confirmed {
		p.reapedClean.Store(true)
		p.releaseAll()
	}
	p.mu.Lock()
	p.lastReceipt = &StopReceipt{Confirmed: confirmed, Detail: detail}
	p.mu.Unlock()
}

func (p *hostPeerProcess) terminateTreeLocked(grace, killWait time.Duration) (bool, string) {
	if !p.supervised {
		return p.guard.terminateTree(p.mainDone, grace, killWait)
	}
	// 父端与监督器使用同一轮停止预算。留出少量时间供父端按已核实身份兜底。
	maxWait := time.Duration(procGuardMaxTimeoutMS) * time.Millisecond
	grace, killWait = min(grace, maxWait), min(killWait, maxWait)
	deadline := time.Now().Add(grace + killWait)
	fallbackReserve := min(300*time.Millisecond, killWait/4)
	p.sendCtrlCmd(procGuardCtrlCmd{
		Action: "stop", GraceMS: max(1, grace.Milliseconds()),
		KillWaitMS: max(1, (killWait - fallbackReserve).Milliseconds()),
	}, true)
	timer := time.NewTimer(max(0, time.Until(deadline)-fallbackReserve))
	defer timer.Stop()
	select {
	case <-p.mainDone:
	case <-timer.C:
	}

	select {
	case <-p.mainDone:
		if p.supervisedCleanAfterMainExit() {
			return true, p.confirmedStopDetail()
		}
	default:
	}

	// 监督器超时或报告未确认时，父端只按已核实身份清理，并使用同一总期限。
	if p.childVerifyGuard != nil {
		p.childVerifyGuard.signalHard()
	}
	remaining := max(0, time.Until(deadline))
	fallbackGrace := min(50*time.Millisecond, remaining/2)
	supOK, supDetail := p.guard.terminateTree(p.mainDone, fallbackGrace, remaining-fallbackGrace)
	childAlive := false
	if p.childVerifyGuard != nil {
		for p.childVerifyGuard.isGroupAlive(true) {
			remaining = time.Until(deadline)
			if remaining <= 0 {
				childAlive = true
				break
			}
			p.childVerifyGuard.signalHard()
			time.Sleep(min(15*time.Millisecond, remaining))
		}
	}
	if supOK && !childAlive {
		if p.supervisedMeta.OwnerDeathGuard == OwnerDeathGuardUnverified && (p.childVerifyGuard != nil && !p.childVerifyGuard.canConfirmCleanExit()) {
			return false, "监督器已退出，但目标独立进程组归属未核实，无法确认无子进程残留"
		}
		// 监督器可能在兜底期间正常退出，保留实际核实到的证明范围。
		return true, p.confirmedStopDetail()
	}
	if childAlive {
		return false, "目标进程树在监督器回收与强制兜底后仍未确认退出"
	}
	return false, supDetail
}

func (p *hostPeerProcess) Terminate(grace, killWait time.Duration) StopReceipt {
	p.termMu.Lock()
	defer p.termMu.Unlock()

	if p.reapedClean.Load() {
		_ = p.stdin.Close()
		_ = p.stdout.Close()
		p.releaseAll()
		return StopReceipt{Confirmed: true, Detail: p.confirmedStopDetail()}
	}
	_ = p.stdin.Close()
	if grace <= 0 {
		grace = procTermGrace
		if grace <= 0 {
			grace = 300 * time.Millisecond
		}
	}
	if killWait <= 0 {
		killWait = joinTimeout
		if killWait <= 0 {
			killWait = 3 * time.Second
		}
	}
	confirmed, detail := p.terminateTreeLocked(grace, killWait)
	if confirmed {
		p.reapedClean.Store(true)
		p.releaseAll()
	}
	_ = p.stdout.Close()
	receipt := StopReceipt{Confirmed: confirmed, Detail: detail}
	p.mu.Lock()
	p.lastReceipt = &receipt
	p.mu.Unlock()
	return receipt
}

func (p *hostPeerProcess) ProbeAlive() bool {
	if p.reapedClean.Load() {
		return false
	}
	select {
	case <-p.mainDone:
		if p.supervised {
			clean := p.supervisedCleanAfterMainExit()
			if clean {
				p.reapedClean.Store(true)
				p.releaseAll()
			}
			return !clean
		}
		if !p.guard.canConfirmCleanExit() {
			return true
		}
		alive := p.guard.isGroupAlive(true)
		if !alive {
			p.reapedClean.Store(true)
			p.releaseAll()
		}
		return alive
	default:
		return true
	}
}

func (p *hostPeerProcess) ReconcileStop(grace, killWait time.Duration) StopReceipt {
	if !p.ProbeAlive() {
		return StopReceipt{Confirmed: true, Detail: p.confirmedStopDetail()}
	}
	return p.Terminate(grace, killWait)
}

// trackedProcess 关联受管进程句柄与元数据，由 processRegistry 统一追踪。
type trackedProcess struct {
	record ProcessRecord
	proc   peerProcess
}

// processRegistry 维护单个 Owner 亲手启动的全部顾问/基础 Agent 进程所有权清单。
// 锁独立于 Owner.mu 与 Conversation.mu，避免任何锁顺序冲突。
type processRegistry struct {
	mu      sync.Mutex
	seq     uint64
	entries map[string]*trackedProcess
	order   []string
}

func newProcessRegistry() *processRegistry {
	return &processRegistry{entries: map[string]*trackedProcess{}}
}

func (r *processRegistry) register(convRef, agentRef string, proc peerProcess, boundary BoundaryStatus) ProcessRecord {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.seq++
	handle := convRef + "#" + strconv.FormatUint(r.seq, 10)
	meta := proc.GuardMeta()
	rec := ProcessRecord{
		Handle:               handle,
		ConversationRef:      convRef,
		AgentRef:             agentRef,
		PID:                  proc.PID(),
		PGID:                 proc.PGID(),
		SupervisorPID:        meta.SupervisorPID,
		Backend:              proc.Backend(),
		IdentityVerification: meta.IdentityVerification,
		OwnerDeathGuard:      meta.OwnerDeathGuard,
		Boundary:             boundary,
		State:                ProcessStateRunning,
		StartedAt:            time.Now().UTC(),
	}
	r.entries[handle] = &trackedProcess{record: rec, proc: proc}
	r.order = append(r.order, handle)
	r.trimTerminatedLocked()
	return rec
}

func (r *processRegistry) updateBoundary(handle string, boundary BoundaryStatus) {
	if handle == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if item, ok := r.entries[handle]; ok {
		item.record.Boundary = boundary
	}
}

func (r *processRegistry) markStopping(handle string) {
	if handle == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if item, ok := r.entries[handle]; ok && item.record.State == ProcessStateRunning {
		item.record.State = ProcessStateStopping
	}
}

func (r *processRegistry) markStopped(handle string, receipt StopReceipt) ProcessRecord {
	if handle == "" {
		return ProcessRecord{StopConfirmed: receipt.Confirmed, Detail: receipt.Detail}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	item, ok := r.entries[handle]
	if !ok {
		return ProcessRecord{Handle: handle, StopConfirmed: receipt.Confirmed, Detail: receipt.Detail}
	}
	item.record.EndedAt = time.Now().UTC()
	item.record.StopConfirmed = receipt.Confirmed
	item.record.Detail = receipt.Detail
	if receipt.Confirmed {
		item.record.State = ProcessStateTerminated
		item.proc = nil // 已确认彻底回收，释放句柄防止任何后续误信号
	} else {
		item.record.State = ProcessStateStopUnconfirmed
	}
	r.trimTerminatedLocked()
	return item.record
}

func (r *processRegistry) markConvUnconfirmed(convRef, detail string) []ProcessRecord {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []ProcessRecord
	for _, h := range r.order {
		item := r.entries[h]
		if item == nil || (convRef != "" && item.record.ConversationRef != convRef) {
			continue
		}
		if item.record.State == ProcessStateRunning || item.record.State == ProcessStateStopping {
			item.record.State = ProcessStateStopUnconfirmed
			item.record.StopConfirmed = false
			if detail != "" {
				item.record.Detail = detail
			}
			item.record.EndedAt = time.Now().UTC()
		}
		if item.record.State == ProcessStateStopUnconfirmed {
			out = append(out, item.record)
		}
	}
	return out
}

// forceTerminateActive 在 Owner.Close 超时时对仍存活的受管句柄再执行一次按原归属强制回收，
// 防止因某个会话循环卡住导致受管进程树滞留。
func (r *processRegistry) forceTerminateActive(grace, killWait time.Duration) {
	r.mu.Lock()
	var targets []*trackedProcess
	for _, h := range r.order {
		item := r.entries[h]
		if item == nil || item.proc == nil {
			continue
		}
		if item.record.State == ProcessStateRunning || item.record.State == ProcessStateStopping || item.record.State == ProcessStateStopUnconfirmed {
			targets = append(targets, item)
		}
	}
	r.mu.Unlock()

	for _, item := range targets {
		proc := item.proc
		if proc == nil {
			continue
		}
		receipt := proc.Terminate(grace, killWait)
		r.markStopped(item.record.Handle, receipt)
	}
}

func (r *processRegistry) list(onlyUnconfirmed bool) []ProcessRecord {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]ProcessRecord, 0, len(r.order))
	for _, h := range r.order {
		item := r.entries[h]
		if item == nil {
			continue
		}
		if onlyUnconfirmed && item.record.State != ProcessStateStopUnconfirmed {
			continue
		}
		out = append(out, item.record)
	}
	return out
}

func (r *processRegistry) unconfirmedForConv(convRef string) []ProcessRecord {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []ProcessRecord
	for _, h := range r.order {
		item := r.entries[h]
		if item == nil || item.record.ConversationRef != convRef {
			continue
		}
		if item.record.State == ProcessStateStopUnconfirmed {
			out = append(out, item.record)
		}
	}
	return out
}

func (r *processRegistry) reconcile(ctx context.Context) []ProcessRecord {
	r.mu.Lock()
	var targets []*trackedProcess
	for _, h := range r.order {
		item := r.entries[h]
		if item == nil || item.record.State != ProcessStateStopUnconfirmed {
			continue
		}
		targets = append(targets, item)
	}
	r.mu.Unlock()

	for _, item := range targets {
		if ctx != nil && ctx.Err() != nil {
			break
		}
		proc := item.proc
		if proc == nil {
			continue
		}
		grace := procTermGrace
		killWait := joinTimeout
		if ctx != nil {
			if dl, ok := ctx.Deadline(); ok {
				rem := time.Until(dl)
				if rem <= 0 {
					break
				}
				if rem < killWait {
					killWait = rem
				}
				if rem/3 < grace && rem/3 > 0 {
					grace = rem / 3
				}
			}
		}
		receipt := proc.ReconcileStop(grace, killWait)
		r.markStopped(item.record.Handle, receipt)
	}
	return r.list(false)
}

func (r *processRegistry) trimTerminatedLocked() {
	const maxHistory = 64
	if len(r.order) <= maxHistory {
		return
	}
	kept := make([]string, 0, len(r.order))
	excess := len(r.order) - maxHistory
	for _, h := range r.order {
		item := r.entries[h]
		if item == nil {
			continue
		}
		if excess > 0 && item.record.State == ProcessStateTerminated {
			delete(r.entries, h)
			excess--
			continue
		}
		kept = append(kept, h)
	}
	r.order = kept
}

func formatCloseReport(unconfirmed []ProcessRecord) CloseReport {
	if len(unconfirmed) == 0 {
		return CloseReport{
			Confirmed: true,
			Summary:   "基础 Agent 的受管范围均已确认停止。仅核对进程组时，组外后代状态未核实。",
		}
	}
	return CloseReport{
		Confirmed:   false,
		Unconfirmed: unconfirmed,
		Summary:     fmt.Sprintf("关闭后仍有 %d 个基础 Agent 进程停止未确认，可能存在子进程残留，请按归属核对后再继续。", len(unconfirmed)),
	}
}
