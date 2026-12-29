package localrecall

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"teda/internal/recall"
)

type persistedState struct {
	Installed     bool      `json:"installed"`
	Enabled       bool      `json:"enabled"`
	ReferenceOnly bool      `json:"reference_only,omitempty"`
	ModelID       string    `json:"model_id"`
	Revision      string    `json:"revision"`
	SHA256        string    `json:"sha256"`
	SizeBytes     int64     `json:"size_bytes"`
	WeightPath    string    `json:"weight_path"`
	InstalledAt   time.Time `json:"installed_at"`
}

// Manager 管理本地离线 Q8 权重安装、启停、可重建向量缓存及 recall.SemanticSearcher 适配。
type Manager struct {
	dataDir            string
	statePath          string
	runtimeRecordPath  string
	serverBinary       string
	spec               ModelSpec
	templateVersion    string
	defaultInstruction string
	minScore           float64
	maxDocRunes        int
	maxQueryRunes      int
	idleTimeout        time.Duration

	cache    *VectorCache
	embedder Embedder
	llamaRT  *LlamaRuntime

	mu        sync.Mutex
	startMu   sync.Mutex
	state     persistedState
	inflight  int
	idleGen   uint64
	idleTimer *time.Timer
	closed    bool
}

func Open(cfg Config) (*Manager, error) {
	spec := DefaultModelSpec()
	if cfg.Spec != nil {
		spec = *cfg.Spec
	}
	if err := ValidateModelSpec(spec); err != nil {
		return nil, err
	}
	absDataDir, err := filepath.Abs(strOrDefault(cfg.DataDir, DefaultDataDir()))
	if err != nil {
		return nil, fmt.Errorf("解析数据目录失败: %w", err)
	}
	if err := os.MkdirAll(absDataDir, 0o700); err != nil {
		return nil, fmt.Errorf("创建数据目录失败: %w", err)
	}
	cache, err := openVectorCache(absDataDir)
	if err != nil {
		return nil, err
	}
	minScore := DefaultMinScore
	if cfg.DisableMinScore {
		minScore = 0
	} else if cfg.MinScore > 0 {
		minScore = cfg.MinScore
	}

	runtimeDir := filepath.Join(absDataDir, "runtime")
	m := &Manager{
		dataDir:            absDataDir,
		statePath:          filepath.Join(absDataDir, "model-state.json"),
		runtimeRecordPath:  filepath.Join(runtimeDir, "runtime.json"),
		serverBinary:       absCleanPath(strOrDefault(cfg.ServerBinary, DefaultServerBinary())),
		spec:               spec,
		templateVersion:    strOrDefault(cfg.TemplateVersion, DefaultTemplateVersion),
		defaultInstruction: strOrDefault(cfg.DefaultInstruction, DefaultInstruction),
		minScore:           minScore,
		maxDocRunes:        orDefault(cfg.MaxDocRunes, DefaultMaxDocRunes),
		maxQueryRunes:      orDefault(cfg.MaxQueryRunes, DefaultMaxQueryRunes),
		idleTimeout:        orDefault(cfg.IdleTimeout, DefaultIdleTimeout),
		cache:              cache,
		embedder:           cfg.Embedder,
	}
	if m.embedder == nil {
		m.llamaRT = NewLlamaRuntime(RuntimeConfig{
			ServerBinary: m.serverBinary, RuntimeDir: runtimeDir,
			Threads: cfg.Threads, ContextSize: cfg.ContextSize, ExpectedDim: spec.Dim,
			StartupTimeout: cfg.StartupTimeout, RequestTimeout: cfg.RequestTimeout,
		})
		m.embedder = m.llamaRT
	}
	m.state = m.loadState()
	return m, nil
}

func (m *Manager) Close() error {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return nil
	}
	m.closed = true
	m.invalidateIdleLocked()
	m.mu.Unlock()
	return errors.Join(m.embedder.Stop(context.Background()), m.cache.Close())
}

func (m *Manager) Install(ctx context.Context, localPath string, opts InstallOptions) (ModelStatus, error) {
	ctx = bgCtx(ctx)
	if strings.TrimSpace(localPath) == "" || isRemoteRef(localPath) {
		return ModelStatus{}, fmt.Errorf("%w: 必须提供本地 GGUF 权重路径", ErrOfflineOnly)
	}
	absSrc, err := filepath.Abs(localPath)
	if err != nil {
		return ModelStatus{}, fmt.Errorf("解析本地权重路径失败: %w", err)
	}
	targetPath, actualHash := absSrc, ""
	if opts.ReferenceOnly {
		if _, actualHash, err = VerifyWeightFile(ctx, absSrc, m.spec, true); err != nil {
			return ModelStatus{}, err
		}
	} else {
		dest := filepath.Join(m.dataDir, "models", m.spec.Revision, m.spec.Filename)
		if actualHash, err = copyAndVerifyWeight(ctx, absSrc, dest, m.spec); err != nil {
			return ModelStatus{}, err
		}
		targetPath = dest
	}

	next := persistedState{
		Installed: true, Enabled: !opts.Disabled, ReferenceOnly: opts.ReferenceOnly,
		ModelID: m.spec.ModelID(), Revision: m.spec.Revision, SHA256: actualHash,
		SizeBytes: m.spec.SizeBytes, WeightPath: targetPath, InstalledAt: time.Now().UTC(),
	}
	if err := m.mutateState(ctx, true, func(cur *persistedState) error {
		*cur = next
		return nil
	}); err != nil {
		return ModelStatus{}, fmt.Errorf("保存模型安装状态失败: %w", err)
	}
	return m.status(ctx, false, actualHash)
}

func (m *Manager) Enable(ctx context.Context) (ModelStatus, error)  { return m.setEnabled(ctx, true) }
func (m *Manager) Disable(ctx context.Context) (ModelStatus, error) { return m.setEnabled(ctx, false) }

func (m *Manager) setEnabled(ctx context.Context, enable bool) (ModelStatus, error) {
	ctx = bgCtx(ctx)
	var actualHash string
	if enable {
		st := m.loadState()
		if !st.Installed {
			return ModelStatus{}, ErrNotInstalled
		}
		var err error
		if _, actualHash, err = VerifyWeightFile(ctx, st.WeightPath, m.spec, true); err != nil {
			return ModelStatus{}, err
		}
	}
	if err := m.mutateState(ctx, !enable, func(cur *persistedState) error {
		if enable && !cur.Installed {
			return ErrNotInstalled
		}
		if cur.Installed {
			cur.Enabled = enable
		}
		return nil
	}); err != nil {
		return ModelStatus{}, err
	}
	return m.status(ctx, false, actualHash)
}

func (m *Manager) Start(ctx context.Context) (ModelStatus, error) {
	ctx = bgCtx(ctx)
	m.startMu.Lock()
	defer m.startMu.Unlock()
	weightPath, actualHash, err := m.checkReadyToRun(ctx, true)
	if err != nil {
		return ModelStatus{}, err
	}
	// 显式启动前使旧空闲回收定时器失效，防止旧 timer 误杀刚拉起的进程。
	m.mu.Lock()
	m.invalidateIdleLocked()
	m.mu.Unlock()
	if err := m.embedder.Start(ctx, weightPath); err != nil {
		return ModelStatus{}, err
	}
	return m.status(ctx, false, actualHash)
}

// StartDetached 启动或复用与目标权重实际摘要、身份和真实可执行文件完全一致的分离进程。
func (m *Manager) StartDetached(ctx context.Context) (ModelStatus, error) {
	ctx = bgCtx(ctx)
	if m.llamaRT == nil {
		return ModelStatus{}, fmt.Errorf("%w: 当前管理器使用自定义嵌入器，不支持分离进程启动", ErrInvalidConfig)
	}
	m.startMu.Lock()
	defer m.startMu.Unlock()
	weightPath, actualHash, err := m.checkReadyToRun(ctx, true)
	if err != nil {
		return ModelStatus{}, err
	}
	info, err := m.llamaRT.StartDetached(ctx, weightPath, m.spec.ModelID(), actualHash, m.runtimeRecordPath)
	if err != nil {
		return ModelStatus{}, err
	}
	st, err := m.status(ctx, false, actualHash)
	if err != nil {
		return ModelStatus{}, err
	}
	st.Runtime, st.Running = info, info.Running
	return st, nil
}

func (m *Manager) Stop(ctx context.Context) error {
	m.startMu.Lock()
	defer m.startMu.Unlock()
	m.mu.Lock()
	m.invalidateIdleLocked()
	m.mu.Unlock()
	return m.embedder.Stop(bgCtx(ctx))
}

func (m *Manager) StopDetached(ctx context.Context) error {
	return StopDetachedRuntime(bgCtx(ctx), m.runtimeRecordPath)
}

func (m *Manager) Verify(ctx context.Context) (ModelStatus, error) { return m.Status(ctx, true) }
func (m *Manager) ClearCache(ctx context.Context) error            { return m.cache.Clear(bgCtx(ctx)) }
func (m *Manager) CacheStats(ctx context.Context) (CacheStats, error) {
	return m.cache.Stats(bgCtx(ctx))
}
func (m *Manager) Status(ctx context.Context, verifyHash bool) (ModelStatus, error) {
	return m.status(ctx, verifyHash, "")
}
func (m *Manager) SemanticSearcher() recall.SemanticSearcher { return m.Search }

// status 汇总安装、权重、进程与缓存状态；Verified 仅在本次完整核对过 SHA-256 且匹配时为真。
func (m *Manager) status(ctx context.Context, verifyHash bool, checkedDigest string) (ModelStatus, error) {
	ctx = bgCtx(ctx)
	st := m.loadState()
	cacheStats, err := m.cache.Stats(ctx)
	if err != nil {
		return ModelStatus{}, err
	}
	binOK := CheckServerBinary(m.serverBinary) == nil
	rtInfo := m.embedder.Info()
	if !rtInfo.Running {
		rtInfo, _ = InspectDetachedRuntime(m.runtimeRecordPath)
	}
	out := ModelStatus{
		Installed: st.Installed, Enabled: st.Enabled, Running: rtInfo.Running,
		ReferenceOnly: st.ReferenceOnly, ModelID: m.spec.ModelID(), Revision: m.spec.Revision,
		WeightPath: st.WeightPath, ExpectedSHA256: m.spec.SHA256, ExpectedBytes: m.spec.SizeBytes,
		TemplateVersion: m.templateVersion, ServerBinary: m.serverBinary, ServerBinaryExists: binOK,
		Runtime: rtInfo, Cache: cacheStats, InstalledAt: st.InstalledAt,
	}
	if !st.Installed {
		out.Reason = "本地 Q8 语义模型未安装，可继续使用维度树与 BM25"
		return out, nil
	}
	if st.Revision != m.spec.Revision || !strings.EqualFold(st.SHA256, m.spec.SHA256) {
		out.Reason = "已登记模型修订或摘要与当前固定规格不一致，请重新安装"
		return out, nil
	}
	if checkedDigest != "" {
		out.ActualBytes, out.ActualSHA256 = m.spec.SizeBytes, checkedDigest
	} else {
		var verr error
		out.ActualBytes, out.ActualSHA256, verr = VerifyWeightFile(ctx, st.WeightPath, m.spec, verifyHash)
		if verr != nil {
			out.Reason = verr.Error()
			return out, nil
		}
	}
	out.Verified = verifyHash || checkedDigest != ""
	switch {
	case !st.Enabled:
		out.Reason = "本地 Q8 语义模型已安装但当前关闭"
	case !binOK && m.llamaRT != nil:
		out.Reason = "权重校验通过，但本地 llama-server 不可用"
	default:
		out.Ready = true
		out.Reason = "本地 Q8 语义模型可用（本次未核对摘要，verify 可完整校验）"
		if out.Verified {
			out.Reason = "本地 Q8 语义模型就绪"
		}
	}
	return out, nil
}

// Search 在给定授权快照内执行离线语义召回，编码前与返回前均复核授权范围，并按权限/版本/模板隔离缓存。
func (m *Manager) Search(ctx context.Context, snap recall.Snapshot, queryText, instruction string, limit int) (recall.SemanticResponse, error) {
	ctx = bgCtx(ctx)
	resp := recall.SemanticResponse{ModelID: m.spec.ModelID(), ModelKind: recall.SemanticModelGeneral, Hits: []recall.SemanticHit{}}
	if err := ctx.Err(); err != nil {
		return resp, err
	}
	if err := checkGrant(snap.Grant); err != nil {
		return resp, err
	}
	if _, _, err := m.checkReadyToRun(ctx, false); err != nil {
		return resp, fmt.Errorf("%w: %w", recall.ErrModelUnavailable, err)
	}
	if strings.TrimSpace(queryText) == "" || len(snap.Entries) == 0 {
		return resp, nil
	}

	allowed := allowedIDSet(snap.Grant.AllowedEntryIDs)
	entries := selectAuthorizedEntries(snap.Entries, snap.Grant, allowed, time.Now())
	if len(entries) == 0 {
		return resp, nil
	}

	if err := m.beginUse(); err != nil {
		return resp, err
	}
	defer m.endUse()
	if err := m.ensureRunning(ctx); err != nil {
		return resp, err
	}

	partitionKey, scopeDigest := BuildPartitionKey(snap)
	type entryVec struct {
		entry recall.Entry
		vec   []float32
	}
	vecs := make([]entryVec, 0, len(entries))
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return resp, err
		}
		docText := FormatEntryText(entry, m.maxDocRunes)
		if docText == "" {
			continue
		}
		vec, err := m.embedEntry(ctx, VectorKey{
			PartitionKey: partitionKey, EntryID: entry.ID, EntryRevision: entry.Revision, EntryKind: entry.Kind,
			DocSHA256: sha256HexString(docText), ModelID: m.spec.ModelID(), ModelSHA256: m.spec.SHA256,
			TemplateVersion: m.templateVersion, AuthRevision: snap.Revision.AuthRevision,
			CatalogRevision: snap.Revision.CatalogRevision, SubjectID: snap.Grant.SubjectID,
			ScopeDigest: scopeDigest, Dim: m.spec.Dim,
		}, docText)
		if err != nil {
			return resp, err
		}
		vecs = append(vecs, entryVec{entry: entry, vec: vec})
	}
	if len(vecs) == 0 {
		return resp, nil
	}

	qVec, err := m.embedder.Embed(ctx, FormatQuery(strOrDefault(instruction, m.defaultInstruction), queryText, m.maxQueryRunes))
	if err != nil {
		return resp, err
	}

	type scoredEntry struct {
		entry recall.Entry
		score float64
	}
	scored := make([]scoredEntry, 0, len(vecs))
	for _, item := range vecs {
		if score := DotProduct(qVec, item.vec); score > 0 && score >= m.minScore && !math.IsNaN(score) && !math.IsInf(score, 0) {
			scored = append(scored, scoredEntry{entry: item.entry, score: score})
		}
	}
	slices.SortStableFunc(scored, func(a, b scoredEntry) int {
		return cmp.Or(cmp.Compare(b.score, a.score), cmp.Compare(a.entry.ID, b.entry.ID))
	})
	if limit > 0 && len(scored) > limit {
		scored = scored[:limit]
	}

	// 返回前再次复核授权、范围与有效期，确保编码期间失效或越出范围的条目不被返回。
	if err := checkGrant(snap.Grant); err != nil {
		return resp, err
	}
	now := time.Now()
	for _, s := range scored {
		if entryAllowed(s.entry, snap.Grant, allowed, now) {
			resp.Hits = append(resp.Hits, recall.SemanticHit{
				EntryID: s.entry.ID,
				Score:   s.score,
				Reason:  fmt.Sprintf("通用 Q8 离线语义匹配（模型=%s 模板=%s 余弦=%.3f）", m.spec.Name, m.templateVersion, s.score),
			})
		}
	}
	return resp, nil
}

func (m *Manager) embedEntry(ctx context.Context, key VectorKey, docText string) ([]float32, error) {
	if vec, hit, err := m.cache.Get(ctx, key); err != nil || hit {
		return vec, err
	}
	vec, err := m.embedder.Embed(ctx, docText)
	if err != nil {
		return nil, err
	}
	if err := m.cache.Put(ctx, key, vec); err != nil {
		return nil, err
	}
	return vec, nil
}

func (m *Manager) beginUse() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return fmt.Errorf("%w: 管理器已关闭", ErrRuntimeUnavailable)
	}
	m.inflight++
	m.invalidateIdleLocked()
	return nil
}

func (m *Manager) endUse() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.inflight--
	if m.closed || m.idleTimeout <= 0 || m.inflight > 0 {
		return
	}
	gen := m.idleGen
	m.idleTimer = time.AfterFunc(m.idleTimeout, func() { m.reapIdle(gen) })
}

func (m *Manager) invalidateIdleLocked() {
	m.idleGen++
	if m.idleTimer != nil {
		m.idleTimer.Stop()
		m.idleTimer = nil
	}
}

// reapIdle 仅在代数与在途计数完全匹配时回收空闲进程，避免延迟触发的旧定时器杀掉新拉起的进程。
func (m *Manager) reapIdle(gen uint64) {
	m.startMu.Lock()
	defer m.startMu.Unlock()
	m.mu.Lock()
	if m.closed || m.inflight != 0 || m.idleGen != gen {
		m.mu.Unlock()
		return
	}
	m.idleTimer = nil
	m.mu.Unlock()
	_ = m.embedder.Stop(context.Background())
}

func (m *Manager) ensureRunning(ctx context.Context) error {
	m.startMu.Lock()
	defer m.startMu.Unlock()
	if m.embedder.Running() {
		return nil
	}
	weightPath, _, err := m.checkReadyToRun(ctx, true)
	if err != nil {
		return fmt.Errorf("%w: %w", recall.ErrModelUnavailable, err)
	}
	if err := m.embedder.Start(ctx, weightPath); err != nil {
		if errors.Is(err, ErrServerBinaryMissing) {
			return fmt.Errorf("%w: %w", recall.ErrModelUnavailable, err)
		}
		return err
	}
	return nil
}

func (m *Manager) checkReadyToRun(ctx context.Context, checkHash bool) (string, string, error) {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return "", "", fmt.Errorf("%w: 管理器已关闭", ErrRuntimeUnavailable)
	}
	st := m.loadStateLocked()
	m.mu.Unlock()

	if !st.Installed {
		return "", "", ErrNotInstalled
	}
	if !st.Enabled {
		return "", "", ErrModelDisabled
	}
	if st.Revision != m.spec.Revision || !strings.EqualFold(st.SHA256, m.spec.SHA256) {
		return "", "", fmt.Errorf("%w: 已安装模型修订或摘要与固定规格不一致", ErrWeightCorrupted)
	}
	_, actualHash, err := VerifyWeightFile(ctx, st.WeightPath, m.spec, checkHash)
	if err != nil {
		_ = m.embedder.Stop(context.Background())
		return "", "", err
	}
	return st.WeightPath, actualHash, nil
}

func (m *Manager) mutateState(ctx context.Context, stopProcs bool, mutate func(*persistedState) error) error {
	if stopProcs {
		m.startMu.Lock()
		defer m.startMu.Unlock()
		if err := StopDetachedRuntime(ctx, m.runtimeRecordPath); err != nil {
			return err
		}
	}
	m.mu.Lock()
	if stopProcs {
		m.invalidateIdleLocked()
	}
	st := m.loadStateLocked()
	if err := mutate(&st); err != nil {
		m.mu.Unlock()
		return err
	}
	if err := writeJSONAtomic(m.statePath, st, 0o600); err != nil {
		m.mu.Unlock()
		return err
	}
	m.state = st
	m.mu.Unlock()
	if stopProcs {
		_ = m.embedder.Stop(ctx)
	}
	return nil
}

func (m *Manager) loadState() persistedState {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.loadStateLocked()
}

func (m *Manager) loadStateLocked() persistedState {
	if raw, err := os.ReadFile(m.statePath); err == nil {
		var st persistedState
		if json.Unmarshal(raw, &st) == nil {
			m.state = st
		}
	}
	return m.state
}

func checkGrant(g recall.Grant) error {
	if g.Revoked || len(g.AllowedPurposes) == 0 || (len(g.AllowedEntryIDs) == 0 && !g.TrustSnapshotEntries) {
		return fmt.Errorf("%w: 授权已撤销或未授出可见目录权限", recall.ErrAccessDenied)
	}
	return nil
}

func allowedIDSet(ids []string) map[string]bool {
	if len(ids) == 0 {
		return nil
	}
	out := make(map[string]bool, len(ids))
	for _, id := range ids {
		if t := strings.TrimSpace(id); t != "" {
			out[t] = true
		}
	}
	return out
}

func selectAuthorizedEntries(in []recall.Entry, g recall.Grant, allowed map[string]bool, now time.Time) []recall.Entry {
	seen := make(map[string]bool, len(in))
	out := make([]recall.Entry, 0, len(in))
	for _, raw := range in {
		id := strings.TrimSpace(raw.ID)
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		raw.ID = id
		if entryAllowed(raw, g, allowed, now) {
			out = append(out, raw)
		}
	}
	return out
}

// entryAllowed 对齐 internal/recall/tree.go 的条目级授权、业务范围、状态与有效期过滤规则。
func entryAllowed(e recall.Entry, g recall.Grant, allowed map[string]bool, now time.Time) bool {
	if len(allowed) > 0 && !allowed[e.ID] {
		return false
	}
	if len(e.AllowedPurposes) > 0 && !slices.ContainsFunc(e.AllowedPurposes, func(p string) bool {
		return slices.Contains(g.AllowedPurposes, p)
	}) {
		return false
	}
	subject := strings.TrimSpace(g.SubjectID)
	if len(e.AllowedSubjects) > 0 && (subject == "" || !slices.Contains(e.AllowedSubjects, subject)) {
		return false
	}
	for k, v := range e.Scope {
		if v != "" && g.Scope[k] != v {
			return false
		}
	}
	return (e.Status == "" || e.Status == recall.EntryActive) &&
		(e.ValidFrom == nil || !now.Before(*e.ValidFrom)) &&
		(e.ValidUntil == nil || now.Before(*e.ValidUntil))
}

func copyAndVerifyWeight(ctx context.Context, srcPath, destPath string, spec ModelSpec) (string, error) {
	if _, _, err := VerifyWeightFile(ctx, srcPath, spec, false); err != nil {
		return "", err
	}
	var (
		total int64
		sum   string
	)
	// 一趟流式写入临时只读文件并同步计算 SHA-256，校验通过后再原子改名发布。
	tmpPath, err := stageFile(destPath, 0o400, func(w io.Writer) error {
		var cerr error
		total, sum, cerr = copyAndHashFile(ctx, w, srcPath, spec.SizeBytes)
		return cerr
	})
	if err != nil {
		if isCtxErr(err) {
			return "", err
		}
		return "", fmt.Errorf("%w: 复制本地权重失败: %v", ErrWeightCorrupted, err)
	}
	if total != spec.SizeBytes || !strings.EqualFold(sum, spec.SHA256) {
		_ = os.Remove(tmpPath)
		return "", fmt.Errorf("%w: 权重校验失败（字节 %d/%d，摘要 %s）", ErrWeightCorrupted, total, spec.SizeBytes, sum)
	}
	if err := os.Rename(tmpPath, destPath); err != nil {
		_ = os.Remove(tmpPath)
		return "", fmt.Errorf("发布校验后权重失败: %w", err)
	}
	return sum, nil
}
