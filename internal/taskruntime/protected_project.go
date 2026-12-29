package taskruntime

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"teda/internal/boxlite"
	"teda/internal/runmodel"
	"teda/internal/verification"
)

// ProtectedProjectRule 是受信配置为单个受保护原工程装配的只读源清单规则。
// Version 从启动配置的 protected_project_version 继承（当前仅 v1）；规则只提供只读投影，不授予写权限。
type ProtectedProjectRule struct {
	Root    string
	Version int
	Policy  verification.SourceClonePolicy
}

// ReviewedSourceRoot 是原始根的有序只读投影条目：包含真实打开根身份与完整有序清单。
type ReviewedSourceRoot struct {
	Role                string                          `json:"role"`
	Name                string                          `json:"name"`
	Root                string                          `json:"root"`
	Identity            verification.SourceRootIdentity `json:"identity"`
	IdentityFingerprint string                          `json:"identity_fingerprint"`
	Version             int                             `json:"version"`
	ExcludedFiles       []string                        `json:"excluded_files"`
	Manifest            verification.Manifest           `json:"manifest"`
	ManifestDigest      string                          `json:"manifest_digest"`
	Digest              string                          `json:"digest"`
}

type reviewedSourceBinding struct {
	Role                string   `json:"role"`
	Root                string   `json:"root"`
	IdentityFingerprint string   `json:"identity_fingerprint"`
	Version             int      `json:"version"`
	ExcludedFiles       []string `json:"excluded_files"`
	ManifestDigest      string   `json:"manifest_digest"`
}

type reviewedSourceProjectionDigest struct {
	Version int                     `json:"version"`
	Roots   []reviewedSourceBinding `json:"roots"`
}

// ReviewedSourceProjection 是受保护原工程原始根的有序范围及摘要。
// Scoped=false 表示所有根均未与受保护原工程相交，调用方沿用原合同。
type ReviewedSourceProjection struct {
	Scoped bool                 `json:"scoped"`
	Roots  []ReviewedSourceRoot `json:"roots,omitempty"`
	Digest string               `json:"digest,omitempty"`
}

// normalizeProtectedProjectRoots 把受信配置传入的受保护原工程根规范为绝对路径并去重。
func normalizeProtectedProjectRoots(roots []string) ([]string, error) {
	out := make([]string, 0, len(roots))
	seen := map[string]bool{}
	for _, root := range roots {
		if root == "" {
			continue
		}
		root = filepath.Clean(root)
		if !filepath.IsAbs(root) {
			return nil, fmt.Errorf("%w: protected project root must be absolute", ErrInvalid)
		}
		if seen[root] {
			continue
		}
		seen[root] = true
		out = append(out, root)
	}
	return out, nil
}

func normalizeProtectedProjectRules(rules []ProtectedProjectRule) ([]ProtectedProjectRule, error) {
	out := make([]ProtectedProjectRule, 0, len(rules))
	index := make(map[string]int, len(rules))
	for _, rule := range rules {
		if rule.Root == "" {
			continue
		}
		root := filepath.Clean(rule.Root)
		if !filepath.IsAbs(root) {
			return nil, fmt.Errorf("%w: protected project root must be absolute", ErrInvalid)
		}
		if rule.Version == 0 {
			rule.Version = 1
		}
		if rule.Version != 1 {
			return nil, fmt.Errorf("%w: protected project version for %s is unsupported", ErrInvalid, root)
		}
		if err := verification.ValidateSourceClonePolicy(rule.Policy); err != nil {
			return nil, fmt.Errorf("%w: protected project policy for %s: %v", ErrInvalid, root, err)
		}
		policy := verification.SourceClonePolicy{
			ExcludedFiles:      append([]string(nil), rule.Policy.ExcludedFiles...),
			ExcludeGitMetadata: rule.Policy.ExcludeGitMetadata,
		}
		slices.Sort(policy.ExcludedFiles)
		if i, ok := index[root]; ok {
			if out[i].Version != rule.Version ||
				!slices.Equal(out[i].Policy.ExcludedFiles, policy.ExcludedFiles) ||
				out[i].Policy.ExcludeGitMetadata != policy.ExcludeGitMetadata {
				return nil, fmt.Errorf("%w: conflicting protected project policies for %s", ErrInvalid, root)
			}
			continue
		}
		index[root] = len(out)
		out = append(out, ProtectedProjectRule{Root: root, Version: rule.Version, Policy: policy})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Root < out[j].Root })
	for i := 0; i < len(out); i++ {
		for j := i + 1; j < len(out); j++ {
			if protectedRootsOverlap(out[i].Root, out[j].Root) {
				return nil, fmt.Errorf("%w: protected project roots overlap: %s and %s", ErrInvalid, out[i].Root, out[j].Root)
			}
		}
	}
	return out, nil
}

func (rt *Runtime) protectedProjectRuleFor(root string) (ProtectedProjectRule, bool, error) {
	if root == "" {
		return ProtectedProjectRule{}, false, nil
	}
	overlap := false
	for _, protected := range rt.cfg.ProtectedProjectRoots {
		if protectedRootsOverlap(root, protected) {
			overlap = true
			break
		}
	}
	if !overlap {
		for _, rule := range rt.cfg.ProtectedProjects {
			if protectedRootsOverlap(root, rule.Root) {
				overlap = true
				break
			}
		}
	}
	if !overlap {
		return ProtectedProjectRule{}, false, nil
	}
	var matched *ProtectedProjectRule
	for i := range rt.cfg.ProtectedProjects {
		if !protectedRootsOverlap(root, rt.cfg.ProtectedProjects[i].Root) {
			continue
		}
		if matched != nil {
			return ProtectedProjectRule{}, true, fmt.Errorf("%w: multiple protected project policies overlap %s", ErrUnavailable, root)
		}
		matched = &rt.cfg.ProtectedProjects[i]
	}
	if matched == nil {
		return ProtectedProjectRule{}, true, fmt.Errorf("%w: protected project %s has no source policy", ErrUnavailable, root)
	}
	if len(matched.Policy.ExcludedFiles) == 0 {
		return ProtectedProjectRule{}, true, fmt.Errorf("%w: protected project %s has no exact excluded files manifest", ErrUnavailable, matched.Root)
	}
	return *matched, true, nil
}

func protectedProjectRuleMatchesRoot(root string, rule ProtectedProjectRule) bool {
	rootInfo, err := os.Stat(root)
	if err != nil || !rootInfo.IsDir() {
		return false
	}
	ruleInfo, err := os.Stat(rule.Root)
	if err != nil || !ruleInfo.IsDir() {
		return false
	}
	return os.SameFile(rootInfo, ruleInfo)
}

func sourceProjectionRoots(spec runmodel.TaskSpec) []struct{ name, path string } {
	roots := []struct{ name, path string }{{"workspace", spec.Workspace.Root}}
	for i, root := range spec.Workspace.ReadOnly {
		roots = append(roots, struct{ name, path string }{fmt.Sprintf("read_only[%d]", i), root})
	}
	if spec.Verification.ReadRoot != "" {
		roots = append(roots, struct{ name, path string }{"verifier_read_root", spec.Verification.ReadRoot})
	}
	return roots
}

type sourceProjectionEntry struct {
	name    string
	path    string
	rule    ProtectedProjectRule
	overlap bool
}

func reviewedSourceRootFingerprint(identity verification.SourceRootIdentity) string {
	h := sha256.New()
	_, _ = fmt.Fprintf(h, "%s\x00%s", identity.Path, sourceRootIdentityKey(identity.Info))
	if identity.Info != nil {
		_, _ = fmt.Fprintf(h, "\x00%o\x00%d\x00%d\x00%s",
			identity.Info.Mode(), identity.Info.Size(), identity.Info.ModTime().UnixNano(), identity.Info.Name())
	}
	return hex.EncodeToString(h.Sum(nil))
}

// ReviewedSourceProjection 先收集有序实际根与相交规则。无相交立即返回旧合同；
// 有相交时要求 BoxLite 隔离，并逐根生成只读清单绑定（含同一 TaskSpec 中不相交的只读/验收根）。
// 未相交的只读/验收根使用零值过滤，保持其独立流程不变；受保护根缺少策略、配置不可靠或相交不可确认时拒绝。
func (rt *Runtime) ReviewedSourceProjection(ctx context.Context, spec runmodel.TaskSpec) (ReviewedSourceProjection, error) {
	if err := ctx.Err(); err != nil {
		return ReviewedSourceProjection{}, err
	}
	entries := make([]sourceProjectionEntry, 0, 1+len(spec.Workspace.ReadOnly)+1)
	scoped := false
	for _, root := range sourceProjectionRoots(spec) {
		if root.path == "" {
			continue
		}
		rule, overlap, err := rt.protectedProjectRuleFor(root.path)
		if err != nil {
			return ReviewedSourceProjection{}, err
		}
		entries = append(entries, sourceProjectionEntry{name: root.name, path: root.path, rule: rule, overlap: overlap})
		if overlap {
			scoped = true
		}
	}
	if !scoped {
		return ReviewedSourceProjection{}, nil
	}
	verifierImage := spec.Verification.Image
	if verifierImage == "" {
		verifierImage = spec.Runtime.Image
	}
	if !strings.HasPrefix(spec.Runtime.Image, boxlite.ImagePrefix) || !strings.HasPrefix(verifierImage, boxlite.ImagePrefix) {
		return ReviewedSourceProjection{}, fmt.Errorf("%w: protected project source projection requires BoxLite isolation", ErrUnavailable)
	}
	var projection ReviewedSourceProjection
	for _, entry := range entries {
		version := 1
		excluded := []string{}
		policy := verification.SourceClonePolicy{}
		if entry.overlap {
			if !protectedProjectRuleMatchesRoot(entry.path, entry.rule) {
				return ReviewedSourceProjection{}, fmt.Errorf("%w: protected project configuration for %s does not exactly match task root %s", ErrUnavailable, entry.rule.Root, entry.path)
			}
			policy = verification.SourceClonePolicy{
				ExcludedFiles:      append([]string(nil), entry.rule.Policy.ExcludedFiles...),
				ExcludeGitMetadata: entry.rule.Policy.ExcludeGitMetadata,
			}
			slices.Sort(policy.ExcludedFiles)
			excluded = append([]string{}, policy.ExcludedFiles...)
			version = entry.rule.Version
			if version == 0 {
				version = 1
			}
		}
		manifest, identity, err := verification.SourceManifest(ctx, entry.path, policy, rt.cfg.TreeBudget)
		if err != nil {
			return ReviewedSourceProjection{}, err
		}
		if entry.overlap {
			ruleInfo, err := os.Stat(entry.rule.Root)
			if err != nil || !ruleInfo.IsDir() || !os.SameFile(ruleInfo, identity.Info) {
				return ReviewedSourceProjection{}, fmt.Errorf("%w: protected project configuration for %s changed while reading", ErrUnavailable, entry.rule.Root)
			}
		}
		rootDigest := manifest.ContentDigest()
		fingerprint := reviewedSourceRootFingerprint(identity)
		role := entry.name
		projection.Roots = append(projection.Roots, ReviewedSourceRoot{
			Role:                role,
			Name:                role,
			Root:                identity.Path,
			Identity:            identity,
			IdentityFingerprint: fingerprint,
			Version:             version,
			ExcludedFiles:       excluded,
			Manifest:            manifest,
			ManifestDigest:      rootDigest,
			Digest:              rootDigest,
		})
	}
	projection.Scoped = true
	bindings := make([]reviewedSourceBinding, 0, len(projection.Roots))
	for _, root := range projection.Roots {
		files := append([]string{}, root.ExcludedFiles...)
		bindings = append(bindings, reviewedSourceBinding{
			Role:                root.Role,
			Root:                root.Root,
			IdentityFingerprint: root.IdentityFingerprint,
			Version:             root.Version,
			ExcludedFiles:       files,
			ManifestDigest:      root.ManifestDigest,
		})
	}
	raw, err := json.Marshal(reviewedSourceProjectionDigest{Version: 1, Roots: bindings})
	if err != nil {
		return ReviewedSourceProjection{}, err
	}
	sum := sha256.Sum256(raw)
	projection.Digest = hex.EncodeToString(sum[:])
	return projection, nil
}

// checkProtectedProjectDispatch 在尚未具备已验证隔离投影时拒绝涉及受保护原工程的新派工。
// 只检查原 TaskSpec 的 code、read_only 与 verifier 根；读取、同命令回执、旧任务对账不经过此检查。
// 重叠按明确路径包含关系、符号链接解析后的路径以及 os.SameFile 身份判断，不按文件名识别。
func (rt *Runtime) checkProtectedProjectDispatch(spec runmodel.TaskSpec) error {
	if len(rt.cfg.ProtectedProjectRoots) == 0 {
		return nil
	}
	roots := []struct{ name, path string }{{"workspace", spec.Workspace.Root}}
	for i, root := range spec.Workspace.ReadOnly {
		roots = append(roots, struct{ name, path string }{fmt.Sprintf("read_only[%d]", i), root})
	}
	if spec.Verification.ReadRoot != "" {
		roots = append(roots, struct{ name, path string }{"verifier_read_root", spec.Verification.ReadRoot})
	}
	for _, root := range roots {
		for _, protected := range rt.cfg.ProtectedProjectRoots {
			if protectedRootsOverlap(root.path, protected) {
				return fmt.Errorf("%w: protected project %s overlaps task %s root %s; verified isolation projection required before dispatch", ErrUnavailable, protected, root.name, root.path)
			}
		}
	}
	return nil
}

// CheckPersonProjectPlanFile 核验本人固定版规划读取的受保护原工程规则：
// 原根必须与已生效规则完全匹配，路径必须是精确排除文件，且持锁确认没有根重叠的未终止任务。
func (rt *Runtime) CheckPersonProjectPlanFile(root, relPath string) error {
	if rt == nil {
		return fmt.Errorf("%w: protected project runtime unavailable", ErrUnavailable)
	}
	root = filepath.Clean(root)
	if !filepath.IsAbs(root) || relPath == "" {
		return fmt.Errorf("%w: protected project root or file invalid", ErrUnavailable)
	}
	rule, overlap, err := rt.protectedProjectRuleFor(root)
	if err != nil {
		return err
	}
	if !overlap || filepath.Clean(rule.Root) != root || !protectedProjectRuleMatchesRoot(root, rule) {
		return fmt.Errorf("%w: protected project rule for %s does not exactly match root", ErrUnavailable, rule.Root)
	}
	if len(rule.Policy.ExcludedFiles) == 0 || !slices.Contains(rule.Policy.ExcludedFiles, relPath) {
		return fmt.Errorf("%w: protected project file is not an exact excluded file", ErrUnavailable)
	}
	rt.mu.Lock()
	defer rt.mu.Unlock()
	for _, task := range rt.st.Tasks {
		if task.Stage.Terminal() {
			continue
		}
		for _, source := range sourceProjectionRoots(task.Spec) {
			if source.path != "" && protectedRootsOverlap(root, source.path) {
				return fmt.Errorf("%w: active task overlaps protected project root", ErrUnavailable)
			}
		}
	}
	return nil
}

func protectedRootsOverlap(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	absA, errA := filepath.Abs(a)
	absB, errB := filepath.Abs(b)
	if errA != nil || errB != nil {
		return false
	}
	absA, absB = filepath.Clean(absA), filepath.Clean(absB)
	if within(absA, absB) || within(absB, absA) {
		return true
	}
	if realA, errRealA := filepath.EvalSymlinks(absA); errRealA == nil {
		if realB, errRealB := filepath.EvalSymlinks(absB); errRealB == nil {
			realA, realB = filepath.Clean(realA), filepath.Clean(realB)
			if within(realA, realB) || within(realB, realA) {
				return true
			}
		}
	}
	infoA, errStatA := os.Stat(absA)
	infoB, errStatB := os.Stat(absB)
	return errStatA == nil && errStatB == nil && os.SameFile(infoA, infoB)
}
