package conversation

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"

	"github.com/caelis-labs/acp-go-sdk"
)

// 随附适配器只认这一个固定文件：大小与 sha256 都相符才运行，避免执行被替换的任意脚本。
const (
	codexRef      = "codex-acp"
	bundledRel    = "acp/codex-acp.mjs"
	codexModeEnv  = "INITIAL_AGENT_MODE"
	codexPathEnv  = "CODEX_PATH"
	codexReadOnly = "read-only"
	bundledSHA256 = "a1c465ed2667750c1edf30dd459889bb975f7e011a48ea5f64463687ffe4a23b"
	bundledSize   = 2351389

	codexMissing = "未找到可用的 Codex ACP 适配器。请安装受信的 codex-acp 到 PATH，或按 README 放置随附适配器" +
		"（npm 包 @agentclientprotocol/codex-acp 内的 dist/index.js 原文件，改名为后台二进制同级的 acp/codex-acp.mjs）；不会自动下载。"
)

// errReadOnly 表示 Codex 会话未能核实 read-only；此时不发 prompt，也不退到可写模式。
var errReadOnly = errors.New("conversation: read-only mode rejected")

// launch 是一个受信 Agent 的完整启动方式；env 只追加到过滤后的继承环境上。
type launch struct {
	program string
	args    []string
	env     []string
}

// resolve 是 Statuses 与 dial 共用的唯一解析器，一次给出程序、参数与附加环境。reason 非空时不可用，
// 文本不含宿主路径。codex-acp 优先用 PATH 上的受信安装；否则用后台二进制（self）同级 acp/codex-acp.mjs，
// 经 node 启动，子进程 CODEX_PATH 指向本机 codex。不从工作目录搜索，不下载，不改 PATH。
func resolve(a Agent, self string) (launch, string) {
	if a.Ref != codexRef {
		path, err := exec.LookPath(a.Program)
		if err != nil {
			return launch{}, "未找到可执行程序：" + a.Program + "。请先按该 Agent 的原生方式安装并完成登录/模型配置。"
		}
		return launch{program: path, args: a.Args}, ""
	}
	env := []string{codexModeEnv + "=" + codexReadOnly}
	if path, err := exec.LookPath(a.Program); err == nil {
		return launch{program: path, env: env}, ""
	}
	mjs := filepath.Join(filepath.Dir(self), filepath.FromSlash(bundledRel))
	node, codex, problem := "", "", ""
	if self == "" {
		problem = "后台二进制路径不可用"
	} else if err := verifyBundled(mjs); err != nil {
		problem = err.Error()
	} else if node, err = exec.LookPath("node"); err != nil {
		problem = "运行随附适配器还需要 node"
	} else if codex, err = exec.LookPath("codex"); err != nil {
		return launch{}, "未找到可执行程序：codex。请先安装 Codex CLI，并用 codex 原生方式完成登录与模型配置。"
	}
	if problem != "" {
		return launch{}, problem + "。" + codexMissing
	}
	return launch{program: node, args: []string{mjs}, env: append(env, codexPathEnv+"="+codex)}, ""
}

// verifyBundled 先 lstat 拒绝非普通文件（避免打开 FIFO 阻塞），再有界读取核对大小与 sha256。
func verifyBundled(mjs string) error {
	info, err := os.Lstat(mjs)
	if err != nil {
		return errors.New("未找到随附的 Codex ACP 适配器")
	}
	if !info.Mode().IsRegular() {
		return errors.New("随附的 Codex ACP 适配器不是普通文件")
	}
	f, err := os.Open(mjs)
	if err != nil {
		return errors.New("未找到随附的 Codex ACP 适配器")
	}
	defer f.Close()
	if fi, err := f.Stat(); err != nil || fi.Size() != int64(bundledSize) || !fi.Mode().IsRegular() {
		return errors.New("随附的 Codex ACP 适配器与固定版本不符")
	}
	h := sha256.New()
	if n, err := io.Copy(h, io.LimitReader(f, bundledSize+1)); err != nil || n != int64(bundledSize) ||
		hex.EncodeToString(h.Sum(nil)) != bundledSHA256 {
		return errors.New("随附的 Codex ACP 适配器与固定版本不符")
	}
	return nil
}

// selectActive 只认 id 对应 select 的当前值与选项；两者缺一都不算该模式生效。
func selectActive(opts []acp.SessionConfigOption, id acp.SessionConfigId, value acp.SessionConfigValueId) bool {
	for _, opt := range opts {
		if opt.Select != nil && opt.Select.Id == id {
			return opt.Select.CurrentValue == value && hasValue(opt.Select.Options, string(value))
		}
	}
	return false
}
