// Package boxlite runs a pinned offline BoxLite guest and an acpx session.
package boxlite

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"

	"teda/internal/runmodel"
)

//go:embed worker.py guest-agent.sh guest-relay.mjs
var assets embed.FS

const (
	maxBody  = 1024 * 1024
	maxFrame = 2 * maxBody

	// MaxModelStreamBytes also bounds the expanded model stream in guest-relay.mjs.
	MaxModelStreamBytes = 4 * maxBody
)

type Registration struct {
	Python       string            `json:"python" yaml:"python"`
	SDKPath      string            `json:"sdk_path" yaml:"sdk_path"`
	SDKSHA256    string            `json:"sdk_sha256" yaml:"sdk_sha256"`
	Runtime      string            `json:"runtime" yaml:"runtime"`
	Jailer       string            `json:"jailer,omitempty" yaml:"jailer,omitempty"`
	JailerSHA256 string            `json:"jailer_sha256,omitempty" yaml:"jailer_sha256,omitempty"`
	RuntimeFiles map[string]string `json:"runtime_files" yaml:"runtime_files"`
	Image        string            `json:"image" yaml:"image"`
	IndexSHA256  string            `json:"index_sha256" yaml:"index_sha256"`
}

type Runner struct {
	reg   Registration
	state string
}

type Route string

const (
	ModelResponses   Route = "model-responses"
	ModelCompletions Route = "model-completions"
	MCP              Route = "mcp"
)

type Call struct {
	ID      uint64            `json:"id"`
	Route   Route             `json:"route"`
	Method  string            `json:"method"`
	Headers map[string]string `json:"headers"`
	Body    []byte            `json:"body"`
}

type Reply struct {
	ID      uint64            `json:"id"`
	Status  int               `json:"status"`
	Headers map[string]string `json:"headers"`
	Body    []byte            `json:"body"`
}

type relayReply struct {
	Reply
	Gzip bool `json:"gzip,omitempty"`
}

// Forward authorizes and handles a typed call over the private invocation pipe.
type Forward func(context.Context, Call) (Reply, error)

type Turn struct {
	Name       string
	Workspace  string
	ReadOnly   []string
	Candidate  string
	TreeBudget runmodel.TreeBudget
	Agent      string
	Prompt     string
	MCP        bool
	Timeout    time.Duration
	Forward    Forward
	OnEvent    func(json.RawMessage)
}

type Report struct {
	HostArch      string            `json:"host_arch,omitempty"`
	GuestArch     string            `json:"guest_arch,omitempty"`
	ImageDigest   string            `json:"image_digest,omitempty"`
	BoxVersion    string            `json:"boxlite_version,omitempty"`
	ShimSHA256    string            `json:"shim_sha256,omitempty"`
	InstanceID    string            `json:"instance_id,omitempty"`
	BootID        string            `json:"boot_id,omitempty"`
	Versions      map[string]string `json:"versions,omitempty"`
	FileBoundary  bool              `json:"file_boundary_verified"`
	RelayReady    bool              `json:"relay_ready"`
	ModelCalls    int               `json:"model_calls"`
	MCPCalls      int               `json:"mcp_calls"`
	SessionID     string            `json:"session_id,omitempty"`
	StopReason    string            `json:"stop_reason,omitempty"`
	ExitCode      *int              `json:"exit_code,omitempty"`
	Exported      bool              `json:"exported"`
	Removed       bool              `json:"removed"`
	NotDispatched bool              `json:"not_dispatched,omitempty"`
	noGuest       bool
}

type registrationRequest struct {
	Registration
	State string `json:"state"`
}

type request struct {
	Registration registrationRequest `json:"registration"`
	Mode         string              `json:"mode"`
	Name         string              `json:"name"`
	Agent        string              `json:"agent"`
	Prompt       string              `json:"prompt"`
	MCP          bool                `json:"mcp"`
	Timeout      int                 `json:"timeout"`
	Workspace    string              `json:"workspace,omitempty"`
	ReadOnly     []string            `json:"read_only,omitempty"`
	Candidate    string              `json:"candidate,omitempty"`
	TreeBudget   runmodel.TreeBudget `json:"tree_budget"`
}

type message struct {
	Kind string `json:"kind"`
	Report
	Call
	Event json.RawMessage `json:"event"`
	Code  int             `json:"code"`
	Error string          `json:"error"`
}

func New(reg Registration, state string) (*Runner, error) {
	for field, value := range map[string]string{
		"python": reg.Python, "sdk_path": reg.SDKPath, "runtime": reg.Runtime, "image": reg.Image, "state": state,
	} {
		if !filepath.IsAbs(value) || value != filepath.Clean(value) {
			return nil, fmt.Errorf("boxlite: %s 必须为规范的绝对路径", field)
		}
	}
	if !validDigest(reg.SDKSHA256) || !validDigest(reg.IndexSHA256) {
		return nil, errors.New("boxlite: SDK 和 OCI 索引需要有效的 SHA-256")
	}
	if reg.Jailer != "" || reg.JailerSHA256 != "" {
		if !filepath.IsAbs(reg.Jailer) || reg.Jailer != filepath.Clean(reg.Jailer) ||
			filepath.Base(reg.Jailer) != "bwrap" || !validDigest(reg.JailerSHA256) {
			return nil, errors.New("boxlite: bwrap 需要绝对路径与有效的 SHA-256")
		}
	}
	for _, digest := range reg.RuntimeFiles {
		if !validDigest(digest) {
			return nil, errors.New("boxlite: 运行库需要有效的 SHA-256")
		}
	}
	reg.RuntimeFiles = maps.Clone(reg.RuntimeFiles)
	return &Runner{reg: reg, state: state}, nil
}

func validDigest(s string) bool {
	_, err := hex.DecodeString(s)
	return len(s) == 64 && err == nil && strings.ToLower(s) == s
}

var namePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)

func (r *Runner) Probe(ctx context.Context, agent string) (Report, error) {
	return r.invoke(ctx, "probe", Turn{Name: "teda-probe", Agent: agent, Timeout: 45 * time.Second})
}

// CheckNoGuest checks the same owned runtime without starting or stopping any guest.
func (r *Runner) CheckNoGuest(ctx context.Context) (bool, error) {
	report, err := r.invoke(ctx, "check", Turn{Name: "teda-check", Agent: "mcode", Timeout: 5 * time.Second})
	return report.noGuest, err
}

func (r *Runner) Run(ctx context.Context, turn Turn) (Report, error) {
	if (turn.Candidate != "" && turn.Workspace == "") || (turn.Workspace == "" && len(turn.ReadOnly) != 0) {
		return Report{NotDispatched: true}, errors.New("boxlite: 缺少受信工程副本")
	}
	if err := turn.TreeBudget.Validate(); err != nil {
		return Report{NotDispatched: true}, err
	}
	for _, path := range append(append([]string(nil), turn.ReadOnly...), turn.Workspace, turn.Candidate) {
		if path != "" && (!filepath.IsAbs(path) || path != filepath.Clean(path)) {
			return Report{NotDispatched: true}, errors.New("boxlite: 工程与验收副本必须使用规范的绝对路径")
		}
	}
	if turn.Forward == nil || strings.TrimSpace(turn.Prompt) == "" || len(turn.Prompt) > 120*1024 {
		return Report{NotDispatched: true}, errors.New("boxlite: 会话需要有限长度的提示与宿主授权通道")
	}
	return r.invoke(ctx, "turn", turn)
}

func (r *Runner) invoke(ctx context.Context, mode string, turn Turn) (report Report, err error) {
	report.NotDispatched = true
	if runtime.GOOS != "linux" || (runtime.GOARCH != "arm64" && runtime.GOARCH != "amd64") {
		return report, errors.New("boxlite: 当前执行主机没有已实现的隔离核对")
	}
	if !namePattern.MatchString(turn.Name) || (turn.Agent != "mcode" && turn.Agent != "codex") {
		return report, errors.New("boxlite: 不支持的会话名称或 Agent")
	}
	if turn.Timeout < time.Second || turn.Timeout > time.Hour {
		return report, errors.New("boxlite: 会话时限不在支持范围内")
	}
	stage, err := os.MkdirTemp("", "teda-boxlite-")
	if err != nil {
		return report, err
	}
	defer os.RemoveAll(stage)
	for _, name := range []string{"worker.py", "guest-relay.mjs", "guest-agent.sh"} {
		body, err := assets.ReadFile(name)
		if err != nil {
			return report, err
		}
		if err := os.WriteFile(filepath.Join(stage, name), body, 0o644); err != nil {
			return report, err
		}
	}

	limit, cancel := context.WithTimeout(ctx, turn.Timeout+2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(limit, r.reg.Python, "-I", "-B", "-u", filepath.Join(stage, "worker.py"), r.reg.SDKPath)
	cmd.Dir = stage
	path := r.reg.Runtime + ":/usr/local/bin:/usr/bin:/bin"
	if r.reg.Jailer != "" {
		path = filepath.Dir(r.reg.Jailer) + ":" + path
	}
	cmd.Env = []string{
		"HOME=" + stage, "BOXLITE_RUNTIME_DIR=" + r.reg.Runtime,
		"PATH=" + path,
		"RUST_LOG=error",
	}
	input, err := cmd.StdinPipe()
	if err != nil {
		return report, err
	}
	defer input.Close()
	output, err := cmd.StdoutPipe()
	if err != nil {
		return report, err
	}
	defer output.Close()
	if mode != "check" {
		cmd.Cancel = input.Close
		cmd.WaitDelay = 35 * time.Second
	}
	if err := cmd.Start(); err != nil {
		return report, fmt.Errorf("boxlite: 启动隔离管理进程失败: %w", err)
	}
	defer func() {
		_ = input.Close()
		_ = output.Close()
		waitErr := cmd.Wait()
		if err == nil && waitErr != nil {
			err = fmt.Errorf("boxlite: 管理进程异常退出: %w", waitErr)
		}
	}()

	report.NotDispatched = false
	encoder := json.NewEncoder(input)
	if err := encoder.Encode(request{
		Registration: registrationRequest{Registration: r.reg, State: r.state},
		Mode:         mode, Name: turn.Name, Agent: turn.Agent, Prompt: turn.Prompt, MCP: turn.MCP,
		Timeout: int(turn.Timeout / time.Second), Workspace: turn.Workspace, ReadOnly: turn.ReadOnly,
		Candidate: turn.Candidate, TreeBudget: turn.TreeBudget.WithDefaults(),
	}); err != nil {
		return report, err
	}
	return collect(limit, output, encoder, mode, turn)
}

func collect(ctx context.Context, output io.Reader, encoder *json.Encoder, mode string, turn Turn) (r Report, err error) {
	var lastID uint64
	var failure string
	var relayErr error
	allocating := false
	scanner := bufio.NewScanner(output)
	scanner.Buffer(make([]byte, 4096), maxFrame)
	for scanner.Scan() {
		var m message
		if err := json.Unmarshal(scanner.Bytes(), &m); err != nil {
			return r, errors.New("boxlite: 无效的管理进程事件")
		}
		switch m.Kind {
		case "registered":
			r.HostArch, r.GuestArch, r.ImageDigest = m.HostArch, m.GuestArch, m.ImageDigest
			r.BoxVersion, r.ShimSHA256 = m.BoxVersion, m.ShimSHA256
		case "empty":
			r.noGuest = mode == "check"
		case "allocating":
			allocating = true
		case "allocated":
			r.InstanceID = m.InstanceID
		case "isolated":
			r.InstanceID, r.BootID = m.InstanceID, m.BootID
		case "versions":
			r.Versions = m.Versions
		case "file_boundary_verified":
			r.FileBoundary = true
		case "relay_ready":
			r.RelayReady = true
		case "request":
			if m.ID <= lastID {
				return r, errors.New("boxlite: 请求序号重复或倒退")
			}
			lastID = m.ID
			if relayErr != nil {
				continue
			}
			if r.StopReason != "" {
				relayErr = errors.New("boxlite: acpx 回合结束后收到宿主转发请求")
				continue
			}
			reply := forward(ctx, turn, m.Call)
			if reply.Status >= 200 && reply.Status < 300 {
				if m.Route == MCP {
					r.MCPCalls++
				} else {
					r.ModelCalls++
				}
			}
			if err := encoder.Encode(reply); err != nil && ctx.Err() == nil {
				relayErr = fmt.Errorf("boxlite: 无法发送宿主应答: %w", err)
			}
		case "acpx":
			r.observe(m.Event)
			if turn.OnEvent != nil {
				turn.OnEvent(m.Event)
			}
		case "agent_exit":
			r.ExitCode = &m.Code
		case "exported":
			r.Exported = true
		case "removed":
			r.Removed = m.InstanceID != "" && (r.InstanceID == "" || m.InstanceID == r.InstanceID)
		case "failure":
			failure = m.Error
		default:
			return r, errors.New("boxlite: 未知管理进程事件")
		}
	}
	r.NotDispatched = failure != "" && !allocating && r.InstanceID == "" && scanner.Err() == nil
	if ctx.Err() != nil {
		return r, ctx.Err()
	}
	var workerErr error
	if failure != "" {
		workerErr = errors.New("boxlite: " + failure)
	}
	workerErr = errors.Join(workerErr, scanner.Err(), relayErr)
	var exitErr error
	if r.ExitCode != nil && *r.ExitCode != 0 {
		if *r.ExitCode == 5 {
			exitErr = errors.New("boxlite: acpx 权限请求被拒绝或运行被取消（退出码 5）")
		} else {
			exitErr = fmt.Errorf("boxlite: acpx 异常退出（退出码 %d）", *r.ExitCode)
		}
	}
	if workerErr != nil && exitErr == nil {
		return r, workerErr
	}
	turnErr := errors.Join(exitErr, workerErr)
	if mode == "check" && r.noGuest {
		return r, turnErr
	}
	if turnErr == nil && turn.Forward != nil && (!r.FileBoundary || !r.RelayReady || r.ModelCalls == 0 ||
		r.SessionID == "" || r.StopReason == "" || r.ExitCode == nil) {
		turnErr = errors.New("boxlite: 首轮未取得完整的 acpx 执行证据")
	}
	if !r.Removed || r.BootID == "" || r.Versions["acpx"] != "0.26.0" {
		turnErr = errors.Join(turnErr, errors.New("boxlite: 缺少隔离或回收证据"))
	}
	if turn.Candidate != "" && !r.Exported {
		turnErr = errors.Join(turnErr, errors.New("boxlite: 缺少已停止写入后的候选副本"))
	}
	return r, turnErr
}

func (r *Report) observe(raw json.RawMessage) {
	var envelope struct {
		Result struct {
			SessionID  string `json:"sessionId"`
			StopReason string `json:"stopReason"`
		} `json:"result"`
	}
	if json.Unmarshal(raw, &envelope) == nil {
		if envelope.Result.SessionID != "" {
			r.SessionID = envelope.Result.SessionID
		}
		if envelope.Result.StopReason != "" {
			r.StopReason = envelope.Result.StopReason
		}
	}
}

func forward(ctx context.Context, turn Turn, call Call) relayReply {
	denied := relayReply{Reply: Reply{ID: call.ID, Status: http.StatusForbidden, Body: []byte{}}}
	if ctx.Err() != nil || turn.Forward == nil || len(call.Body) > maxBody {
		return denied
	}
	switch call.Route {
	case ModelResponses:
		if turn.Agent != "codex" || call.Method != http.MethodPost {
			return denied
		}
	case ModelCompletions:
		if turn.Agent != "mcode" || call.Method != http.MethodPost {
			return denied
		}
	case MCP:
		if !turn.MCP || (call.Method != http.MethodPost && call.Method != http.MethodGet && call.Method != http.MethodDelete) {
			return denied
		}
	default:
		return denied
	}
	call.Headers = selectHeaders(call.Headers, "accept", "content-type", "content-encoding", "mcp-protocol-version", "mcp-session-id", "mcp-method", "mcp-name")
	reply, err := turn.Forward(ctx, call)
	if err != nil || ctx.Err() != nil || reply.Status < 200 || reply.Status > 599 {
		return denied
	}
	reply.ID = call.ID
	reply.Headers = selectHeaders(reply.Headers, "content-type", "mcp-protocol-version", "mcp-session-id", "allow", "cache-control")
	if reply.Body == nil {
		reply.Body = []byte{}
	}
	if len(reply.Body) <= maxBody {
		return relayReply{Reply: reply}
	}
	if call.Route == MCP || reply.Status >= 300 || reply.Headers["content-type"] != "text/event-stream" ||
		len(reply.Body) > MaxModelStreamBytes {
		return denied
	}
	var compressed bytes.Buffer
	writer := gzip.NewWriter(&compressed)
	_, writeErr := writer.Write(reply.Body)
	if closeErr := writer.Close(); writeErr != nil || closeErr != nil || compressed.Len() > maxBody || ctx.Err() != nil {
		return denied
	}
	reply.Body = compressed.Bytes()
	return relayReply{Reply: reply, Gzip: true}
}

func selectHeaders(headers map[string]string, allow ...string) map[string]string {
	out := make(map[string]string)
	for _, key := range allow {
		if value := headers[key]; value != "" && len(value) <= 4096 && !strings.ContainsAny(value, "\r\n\x00") {
			out[key] = value
		}
	}
	return out
}
