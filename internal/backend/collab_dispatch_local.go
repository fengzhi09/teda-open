package backend

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"teda/internal/collab/fileowner"
	"teda/internal/collab/ledger"
	"teda/internal/collab/pool"
	"teda/internal/uiprotocol"
)

// 本机执行胶合的固定取值，没有一项来自请求。
const (
	// collabDispatchKey 是私有空间账本快照中存放派发账本与受信许可的键。
	collabDispatchKey = "dispatch"
	// collabExecutorDirName 是 collab.json 同目录下存放本机处理器私有目录的子目录名。
	collabExecutorDirName = "collab-executor"
	// collabDispatchLedgerFile 是空间账本的固定文件名，与 collabLedgerDirName 一起定位已登记的账本。
	collabDispatchLedgerFile = "ledger.sqlite"
	// collabDispatchTTL 是派发记录留给本机受领的时间；取固定值，同一派发号重放时请求保持一致。
	collabDispatchTTL = 10 * time.Minute
	// collabDispatchProofBytes 是批准令牌的字节数，令牌文本是它的十六进制。
	collabDispatchProofBytes = 32
	// collabSyntheticBuildPrefix 是 synthetic-build v1 产物的固定前缀：产物只有前缀加原输入。
	collabSyntheticBuildPrefix = "teda.collab.dispatch.synthetic-build.v1\n"
)

// 协作派发错误。文本固定：不含路径、配置内容、令牌或底层错误文本。
var (
	errCollabDispatchPermit = errors.New("协作派发缺少绑定本预览输入的有效宿主批准")
	errCollabDispatchProof  = errors.New("协作派发批准令牌格式无效")
	errCollabDispatchHost   = errors.New("协作派发只允许本机单机配置的工作空间、协作空间、工程、主机与代次")
	errCollabDispatchDir    = errors.New("协作派发的私有目录不受信")
	errCollabDispatchLedger = errors.New("协作派发账本暂不可用")
	errCollabDispatchFacts  = errors.New("协作派发事实与受控合成输入不一致")
)

// collabDispatchPermit 是一条受信宿主批准：绑定的预览输入摘要、操作者与绝对到期时刻。
type collabDispatchPermit struct {
	PreviewDigest pool.Digest `json:"preview_digest"`
	Operator      string      `json:"operator"`
	ExpiresAt     time.Time   `json:"expires_at"`
}

// collabDispatchRecord 是私有空间账本 dispatch 键的内容：ledger 是 pool.Ledger 的 JSON，
// permits 以批准令牌文本的 SHA-256 为键。许可只读：本模块回写派发账本时原样保留，不增不改不删。
type collabDispatchRecord struct {
	Ledger  json.RawMessage            `json:"ledger"`
	Permits map[string]json.RawMessage `json:"permits"`
}

// runCollabLocalDispatch 是服务器本机执行的胶合，只用受信宿主配置与本机文件，不连接任何其他主机。
// root 是宿主 collab.json 所在目录：空间账本在其下 collab-ledger/<协作空间>，处理器私有目录在其下
// collab-executor/<协作空间>/<主机>，两者都不取任何输入。proof 是宿主批准令牌的文本，以它的 SHA-256
// 只在私有空间账本的 dispatch 键下查受信许可；许可须绑定本次输入摘要、操作者非空且未过期，
// 否则不派发、不执行，也不写入。
//
// 空间账本须已由原 teda collab 入口登记，这里的 pool 只读当前账本，不回写授权与登记心跳。
// reconcile 为 false 时以同一任务与原运行派生的稳定派发号调用 pool.Dispatch，重放只认账本原有的记录；
// 候选执行者只有本机，记录的发起者与执行者都是本机之后才建立处理器，由 Executor.Run 在本机受领并执行
// 宿主固定能力 synthetic-build v1。reconcile 为 true 时只按同一派发号调用 pool.Reconcile 并以本机 Probe 作答，
// 不派发也不执行。处理器、私有目录检查与本机文件 I/O 都在授权事务之外，两种情况都在返回成功前用 ReadArtifact
// 核验产物。
func runCollabLocalDispatch(ctx context.Context, cfg collabConfig, root string, facts uiprotocol.CollabDispatchFacts, input []byte, proof string, reconcile bool) (pool.Receipt, error) {
	now := time.Now()
	// 打开账本之前的校验：受信配置、本机限制、批准令牌与受控输入，任何一项不满足都不触碰账本。
	if err := validateCollabConfig(cfg, now); err != nil {
		return pool.Receipt{}, collabDispatchFold(err)
	}
	creds := pool.Credentials{
		SpaceID: pool.SpaceID(cfg.SpaceID), ProjectID: pool.ProjectID(cfg.ProjectRef),
		HostID: pool.HostID(cfg.HostID), Generation: cfg.Generation,
	}
	if !cfg.ExpiresAt.After(now) {
		return pool.Receipt{}, pool.ErrAuthorizationExpired
	}
	if facts.WorkspaceID != cfg.WorkspaceID || facts.SpaceID != cfg.SpaceID || facts.ProjectRef != cfg.ProjectRef ||
		facts.HostID != cfg.HostID || facts.Generation != cfg.Generation {
		return pool.Receipt{}, errCollabDispatchHost
	}
	if facts.Capability != uiprotocol.CollabDispatchCapability || facts.CapabilityRevision != uiprotocol.CollabDispatchCapabilityRevision ||
		strings.TrimSpace(facts.TaskID) == "" || strings.TrimSpace(facts.RunID) == "" ||
		strings.TrimSpace(facts.GoalID) == "" || facts.GoalRevision == 0 {
		return pool.Receipt{}, errCollabDispatchFacts
	}
	key, err := collabDispatchProofKey(proof)
	if err != nil {
		return pool.Receipt{}, err
	}
	// 输入必须是这组事实的受控合成输入：许可绑定的是预览摘要，事实一换输入就换，批准随之失效。
	sum := pool.DigestOf(input)
	if want, err := collabDispatchInput(facts); err != nil || pool.DigestOf(want) != sum {
		return pool.Receipt{}, errCollabDispatchFacts
	}
	executorDir, err := collabDispatchDir(root, cfg)
	if err != nil {
		return pool.Receipt{}, err
	}
	// ledger.Open 会建库：先确认空间账本已由原 teda collab 入口登记，缺失时直接返回，不建目录也不写入。
	// 路径只取宿主根、固定目录名与已校验的协作空间标识；父路径由 ledger.Open 自己核验。
	spaceDir := filepath.Join(root, collabLedgerDirName, cfg.SpaceID)
	info, err := os.Lstat(filepath.Join(spaceDir, collabDispatchLedgerFile))
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0600 || !fileowner.Current(info) {
		return pool.Receipt{}, errCollabDispatchLedger
	}
	store, err := ledger.Open(spaceDir, cfg.SpaceID)
	if err != nil {
		return pool.Receipt{}, collabDispatchFold(err)
	}
	defer store.Close()
	tx := collabDispatchTx{ctx: ctx, update: store.Update, cfg: cfg, key: key, sum: sum}
	id := collabDispatchID(cfg, facts)

	if reconcile {
		executor, err := collabDispatchExecutor(executorDir, creds, true)
		if err != nil {
			return pool.Receipt{}, collabDispatchFold(err)
		}
		// Probe 在事务外读取原机：读取前确认冻结记录的发起者与执行者都是本机、输入摘要与能力和本次许可一致，
		// 读取成功才把冻结记录留给返回前的产物核验。
		var frozen pool.Frozen
		receipt, err := pool.Reconcile(tx, creds, now, id, func(f pool.Frozen) (pool.Completion, error) {
			if f.InitiatorHostID != creds.HostID || f.ExecutorHostID != creds.HostID {
				return pool.Completion{}, errCollabDispatchHost
			}
			if f.InputDigest != sum || f.Capability != uiprotocol.CollabDispatchCapability ||
				f.CapabilityRevision != uiprotocol.CollabDispatchCapabilityRevision {
				return pool.Completion{}, errCollabDispatchFacts
			}
			completion, err := executor.Probe(f)
			if err != nil {
				return completion, err
			}
			frozen = f
			return completion, nil
		})
		if err != nil {
			return pool.Receipt{}, collabDispatchFold(err)
		}
		return collabDispatchVerified(executor, frozen, receipt, input)
	}

	code := collabSyntheticBuildCode()
	delegation, err := pool.Dispatch(tx, creds, now, pool.TaskOrigin{
		DispatchID: id, TaskID: pool.TaskID(facts.TaskID), RunID: pool.RunID(facts.RunID),
		GoalID: pool.GoalID(facts.GoalID), GoalRevision: facts.GoalRevision, InputDigest: sum,
	}, []pool.CapabilityCandidate{{HostID: creds.HostID, Capability: code.Capability, Revision: code.Revision}},
		pool.DispatchRequest{Capability: code.Capability, CapabilityRevision: code.Revision, TTL: collabDispatchTTL})
	if err != nil {
		return pool.Receipt{}, collabDispatchFold(err)
	}
	// 重放依账本只读，或由原机（即本机）受领：发起者或执行者不是本机的记录一律不执行。
	if delegation.InitiatorHostID != creds.HostID || delegation.ExecutorHostID != creds.HostID {
		return pool.Receipt{}, errCollabDispatchHost
	}
	// 派发成立且记录属于本机之后才建立处理器：缺批准、停单与冲突都不留下目录。
	executor, err := collabDispatchExecutor(executorDir, creds, false)
	if err != nil {
		return pool.Receipt{}, err
	}
	receipt, err := executor.Run(tx, now, delegation.Frozen, input)
	if err != nil {
		return pool.Receipt{}, collabDispatchFold(err)
	}
	return collabDispatchVerified(executor, delegation.Frozen, receipt, input)
}

// collabDispatchTx 把 pool 的事务边界适配到私有空间账本的一次 Update。每次 Commit 都在同一事务内按当下时间
// 复核配置有效期与许可、读取当前 pool 与 dispatch，再把快照中还原的权威 pool.State 与派发账本交给 fn。
// 事务内只有内存中的解码与编码：不调用处理器，也没有文件 I/O。提交时只回写 dispatch 键。
type collabDispatchTx struct {
	ctx    context.Context
	update func(context.Context, func(json.RawMessage) (json.RawMessage, error)) error
	cfg    collabConfig
	key    pool.Digest
	sum    pool.Digest
}

// Commit 实现 pool.Tx。
func (t collabDispatchTx) Commit(fn func(*pool.State, *pool.Ledger) error) error {
	return t.update(t.ctx, func(current json.RawMessage) (json.RawMessage, error) {
		now := time.Now()
		if !t.cfg.ExpiresAt.After(now) {
			return nil, pool.ErrAuthorizationExpired
		}
		record, err := collabDispatchLoad(current, t.key, t.sum, now)
		if err != nil {
			return nil, err
		}
		state, err := restoreCollabPool(current)
		if err != nil {
			return nil, err
		}
		if err := collabSingleMachine(state, t.cfg); err != nil {
			return nil, err
		}
		l, err := pool.RestoreLedger(record.Ledger)
		if err != nil {
			return nil, err
		}
		if err := fn(state, l); err != nil {
			return nil, err
		}
		return record.save(l, current)
	})
}

// collabDispatchLoad 在事务内读取当前快照的 dispatch 键并复核许可：令牌散列命中的许可必须绑定本次输入摘要，
// 操作者非空且未过期。任何一项不满足都按授权缺失处理。
func collabDispatchLoad(current json.RawMessage, key, sum pool.Digest, now time.Time) (collabDispatchRecord, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(current, &fields); err != nil {
		return collabDispatchRecord{}, errCollabDispatchLedger
	}
	var record collabDispatchRecord
	if raw := fields[collabDispatchKey]; len(raw) > 0 {
		if err := json.Unmarshal(raw, &record); err != nil {
			return collabDispatchRecord{}, errCollabDispatchLedger
		}
	}
	raw, ok := record.Permits[string(key)]
	if !ok {
		return collabDispatchRecord{}, errCollabDispatchPermit
	}
	var permit collabDispatchPermit
	if err := json.Unmarshal(raw, &permit); err != nil {
		return collabDispatchRecord{}, errCollabDispatchPermit
	}
	if permit.PreviewDigest != sum || strings.TrimSpace(permit.Operator) == "" || !now.Before(permit.ExpiresAt) {
		return collabDispatchRecord{}, errCollabDispatchPermit
	}
	return record, nil
}

// save 用新的派发账本和原样保留的许可重建 dispatch 键，并只把该键合并回快照。
// 派发账本没有变化时（重放既有记录、只读查询）快照原样返回，不写回。
func (r collabDispatchRecord) save(l *pool.Ledger, current json.RawMessage) (json.RawMessage, error) {
	raw, err := json.Marshal(l)
	if err != nil {
		return nil, err
	}
	if bytes.Equal(raw, r.Ledger) {
		return current, nil
	}
	permits := r.Permits
	if permits == nil {
		permits = make(map[string]json.RawMessage)
	}
	value, err := json.Marshal(collabDispatchRecord{Ledger: raw, Permits: permits})
	if err != nil {
		return nil, err
	}
	return mergeCollabSnapshot(current, collabDispatchKey, value)
}

// collabSingleMachine 要求权威 pool 是 T303 单机配置：v1.0 且未启用跨机，本机主机的绑定也不是跨机主机。
func collabSingleMachine(state *pool.State, cfg collabConfig) error {
	if state.Config.Mode != pool.ModeV10 || state.Config.CrossMachineEnabled {
		return errCollabDispatchHost
	}
	for _, host := range state.Hosts {
		if host.SpaceID == pool.SpaceID(cfg.SpaceID) && host.ProjectID == pool.ProjectID(cfg.ProjectRef) &&
			host.HostID == pool.HostID(cfg.HostID) && host.CrossMachine {
			return errCollabDispatchHost
		}
	}
	return nil
}

// collabDispatchID 由同一协作空间、工程、任务与原运行派生稳定的派发号：同一组事实必得同一号，
// 重试因此按账本重放既有记录，同一运行不会得到第二个号。
func collabDispatchID(cfg collabConfig, facts uiprotocol.CollabDispatchFacts) pool.DispatchID {
	var b strings.Builder
	for _, part := range []string{"teda.collab.dispatch.v1", cfg.SpaceID, cfg.ProjectRef, facts.TaskID, facts.RunID} {
		b.WriteString(strconv.Itoa(len(part)))
		b.WriteString(":")
		b.WriteString(part)
	}
	return pool.DispatchID(pool.DigestOf([]byte(b.String())))
}

// collabDispatchInput 按 ui.collab.dispatch 预览的固定格式编码受控合成输入：
// 格式标记与全部事实按固定字段顺序的 JSON，同一组事实必得同一摘要。
func collabDispatchInput(facts uiprotocol.CollabDispatchFacts) ([]byte, error) {
	return json.Marshal(struct {
		Kind string `json:"kind"`
		uiprotocol.CollabDispatchFacts
	}{uiprotocol.CollabDispatchInputKind, facts})
}

// collabDispatchProofKey 校验批准令牌是 32 字节的十六进制文本，并返回其文本的 SHA-256，即许可的键。
func collabDispatchProofKey(proof string) (pool.Digest, error) {
	raw, err := hex.DecodeString(proof)
	if err != nil || len(raw) != collabDispatchProofBytes {
		return "", errCollabDispatchProof
	}
	return pool.DigestOf([]byte(proof)), nil
}

// collabDispatchDir 要求 root 是当前用户所有的 0700 真实目录的绝对规范路径，并返回其下固定的处理器私有目录。
// 各段只取已校验的配置标识，不取任何输入。
func collabDispatchDir(root string, cfg collabConfig) (string, error) {
	if !filepath.IsAbs(root) || filepath.Clean(root) != root || checkCollabPrivateDir(root) != nil {
		return "", errCollabDispatchDir
	}
	return filepath.Join(root, collabExecutorDirName, cfg.SpaceID, cfg.HostID), nil
}

// collabDispatchExecutor 建立本机处理器，只登记宿主固定能力 synthetic-build v1。
// 私有目录从 collab-executor 到 claims、artifacts、results 逐级用 checkCollabPrivateDir 核验：只读对账要求各级
// 都已由原机建立，不补建；新建执行时缺失的一级才用 os.Mkdir 建 0700 目录并复查。各级到位后 NewExecutor 不再建目录。
func collabDispatchExecutor(dir string, creds pool.Credentials, mustExist bool) (*pool.Executor, error) {
	levels := []string{filepath.Dir(filepath.Dir(dir)), filepath.Dir(dir), dir}
	for _, name := range []string{"claims", "artifacts", "results"} {
		levels = append(levels, filepath.Join(dir, name))
	}
	for _, level := range levels {
		if err := collabDispatchDirLevel(level, !mustExist); err != nil {
			if mustExist {
				return nil, pool.ErrDelegationNotFound
			}
			return nil, err
		}
	}
	executor, err := pool.NewExecutor(dir, creds, []pool.CapabilityCode{collabSyntheticBuildCode()})
	if err != nil {
		return nil, errCollabDispatchDir
	}
	return executor, nil
}

// collabDispatchDirLevel 核验一级私有目录：已存在的须通过 checkCollabPrivateDir；缺失时只有 create 为真才用
// os.Mkdir 建 0700 目录并复查。符号链接与其他异常一律拒绝。
func collabDispatchDirLevel(dir string, create bool) error {
	if checkCollabPrivateDir(dir) == nil {
		return nil
	}
	if _, err := os.Lstat(dir); !create || !errors.Is(err, os.ErrNotExist) {
		return errCollabDispatchDir
	}
	// 合法并发请求可能在 Lstat 之后已建好同一级目录：Mkdir 报已存在不算异常，交给复查确认它是真 0700 目录。
	if err := os.Mkdir(dir, 0700); err != nil && !errors.Is(err, os.ErrExist) {
		return errCollabDispatchDir
	}
	if checkCollabPrivateDir(dir) != nil {
		return errCollabDispatchDir
	}
	return nil
}

// collabSyntheticBuildCode 是本机唯一登记的处理器代码。产物只有固定前缀加原输入，
// 不读取任何文件，也不调用任何命令；字节数即前缀与输入之和。
func collabSyntheticBuildCode() pool.CapabilityCode {
	return pool.CapabilityCode{
		Capability: uiprotocol.CollabDispatchCapability, Revision: uiprotocol.CollabDispatchCapabilityRevision,
		Run: func(input []byte) ([]byte, error) {
			out := make([]byte, 0, len(collabSyntheticBuildPrefix)+len(input))
			out = append(out, collabSyntheticBuildPrefix...)
			return append(out, input...), nil
		},
	}
}

// collabDispatchVerified 在返回成功前用 ReadArtifact 核验回执：产物须能在本机读回、摘要与回执一致，
// 且恰是 synthetic-build 对本次输入的产物（固定前缀加输入）。核验只读，不执行也不写入。
func collabDispatchVerified(executor *pool.Executor, frozen pool.Frozen, receipt pool.Receipt, input []byte) (pool.Receipt, error) {
	if receipt.DispatchID != frozen.DispatchID || receipt.ExecutorHostID != frozen.ExecutorHostID ||
		receipt.ExecutionCount != 1 || receipt.Artifact == nil {
		return pool.Receipt{}, pool.ErrDispatchUnknown
	}
	artifact, err := executor.ReadArtifact(frozen, receipt.Artifact.Digest)
	if err != nil {
		return pool.Receipt{}, collabDispatchFold(err)
	}
	want := make([]byte, 0, len(collabSyntheticBuildPrefix)+len(input))
	want = append(want, collabSyntheticBuildPrefix...)
	want = append(want, input...)
	if !bytes.Equal(artifact, want) || receipt.Artifact.Size != int64(len(artifact)) {
		return pool.Receipt{}, pool.ErrArtifactMismatch
	}
	return receipt, nil
}

// collabDispatchFold 把错误折叠为固定类别：清单内的错误只保留类别值本身，供 errors.Is 判别；
// 其余错误（账本、处理器文件、配置解码）的文本可能带路径或配置内容，一律换成本模块的固定错误。
// 任何返回的错误都不含令牌。
func collabDispatchFold(err error) error {
	for _, kind := range []error{
		errCollabDispatchPermit, errCollabDispatchProof, errCollabDispatchHost, errCollabDispatchDir, errCollabDispatchFacts,
		errCollabDisabled, errCollabConfigUnsafe, errCollabConfigMalformed, errCollabSpaceMismatch, errCollabRecordConflict,
		ledger.ErrSpaceMismatch, context.Canceled, context.DeadlineExceeded,
		pool.ErrResultUnknown, pool.ErrDispatchUnknown, pool.ErrTaskDispatched, pool.ErrDispatchConflict, pool.ErrDispatchExpired,
		pool.ErrDelegationNotFound, pool.ErrInputMismatch, pool.ErrArtifactMismatch,
		pool.ErrUnauthorized, pool.ErrStaleGeneration, pool.ErrAuthorizationRevoked, pool.ErrAuthorizationExpired,
		pool.ErrHostRevoked, pool.ErrHostNotRegistered, pool.ErrHostOffline, pool.ErrNoExecutor,
		pool.ErrCapabilityNotGranted, pool.ErrCrossMachineDisabled, pool.ErrStaleHeartbeat,
		pool.ErrInvalidConfig, pool.ErrInvalidIdentity, pool.ErrInvalidRequest, pool.ErrInvalidDigest, pool.ErrInvalidValidity,
		pool.ErrRoleNotRegistered, pool.ErrInstanceConflict, pool.ErrHostBindingConflict,
	} {
		if errors.Is(err, kind) {
			return kind
		}
	}
	return errCollabDispatchLedger
}
