package verification

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"

	"teda/internal/goalcheck"
	"teda/internal/runmodel"
)

// goalBindScheme 是目标断言绑定摘要的版本标记；摘要输入变化时必须换版本，避免新旧摘要互相冒充。
const goalBindScheme = "teda.goal-assertions.v1"

const (
	goalCheckName     = "goal-assertions"
	goalChecksDirName = "goal-checks"
)

// goalCheckArgv 是系统固定验收脚本的唯一入口：node 直接运行 /checks/check.js，
// 不接受候选内脚本、解释器选项或 inline 代码。
func goalCheckArgv() []string {
	return []string{"node", "/checks/check.js"}
}

// BindGoalAssertions 把本目标当次已确认的断言绑定到已登记验收档位上。
//
// 该函数只做参数构造与既有 ProfileDigest 校验，不写盘、不覆盖持久登记、不影响其他运行：
//   - 原登记摘要放入 RegisteredDigest 并原样保留；绑定后的 Digest 由服务端按原登记、
//     规范化断言、允许路径、实际固定脚本字节与执行模式重新计算，绝不采用客户端摘要。
//   - ManagedAssertions 为真时，本次断言替代旧目标的自动断言，AllowedPaths 取本次明确批准的
//     断言路径；为假时保留工程自定义 AllowedPaths，不放大既有约束。
//   - 断言先经 goalcheck.ValidateAssertions 校验；无断言时原样返回（原版档位继续原行为）。
//   - 登记摘要缺失、漂移或断言非法都返回错误，调用方不得继续提交。
func BindGoalAssertions(profile runmodel.VerifierProfile, assertions []goalcheck.Assertion) (runmodel.VerifierProfile, error) {
	return BindGoalAssertionsWithBudget(profile, assertions, runmodel.TreeBudget{})
}

// BindGoalAssertionsWithBudget 按给定有效单棵树预算重算原登记摘要并绑定目标断言；
// 预算只决定超限的验收树是否被拒绝，不改变摘要内容，也不放宽登记漂移校验。
func BindGoalAssertionsWithBudget(profile runmodel.VerifierProfile, assertions []goalcheck.Assertion, budget runmodel.TreeBudget) (runmodel.VerifierProfile, error) {
	if len(assertions) == 0 {
		return cloneVerifierProfile(profile), nil
	}
	if err := goalcheck.ValidateAssertions(assertions); err != nil {
		return runmodel.VerifierProfile{}, fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	canonical, err := goalcheck.CanonicalAssertions(assertions)
	if err != nil {
		return runmodel.VerifierProfile{}, fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	registered := strings.TrimSpace(profile.RegisteredDigest)
	if registered == "" {
		registered = strings.TrimSpace(profile.Digest)
	}
	if registered == "" {
		return runmodel.VerifierProfile{}, fmt.Errorf("%w: verifier profile has no registered digest", ErrTampered)
	}
	// 登记摘要必须由当前档位内容重算得出，不能信任调用方传入的摘要。
	// 自动登记的 AllowedPaths 会被本次断言替代，因此先从固定资料恢复原登记允许路径再重算。
	if profile.ManagedAssertions && len(profile.GoalAssertions) == 0 {
		oldPaths, err := managedRegisteredPaths(profile)
		if err != nil {
			return runmodel.VerifierProfile{}, err
		}
		// 自动登记的允许范围必须恰好等于固定资料中的断言路径，否则无法在替代后仍证明原登记未漂移。
		if !slices.Equal(profile.AllowedPaths, oldPaths) {
			return runmodel.VerifierProfile{}, fmt.Errorf("%w: managed verifier AllowedPaths do not match fixed assertions", ErrTampered)
		}
	}
	orig, err := registeredVerifierProfile(profile)
	if err != nil {
		return runmodel.VerifierProfile{}, err
	}
	actual, err := ProfileDigestWithBudget(orig, profile.Image, budget)
	if err != nil {
		return runmodel.VerifierProfile{}, fmt.Errorf("%w: verifier profile: %w", ErrInvalid, err)
	}
	if actual != registered {
		return runmodel.VerifierProfile{}, fmt.Errorf("%w: verifier profile digest drift (actual %s, registered %s)", ErrTampered, actual, registered)
	}

	out := cloneVerifierProfile(profile)
	out.GoalAssertions = runmodel.CloneGoalAssertions(canonical)
	out.RegisteredDigest = registered
	if profile.ManagedAssertions {
		// 系统自动生成的登记：本次明确批准的断言路径就是新的允许范围。
		out.AllowedPaths = goalcheck.AssertionPaths(canonical)
	}
	// 自定义工程档位的 AllowedPaths 是既有工程约束，保持原值，绝不放大。

	files, err := goalcheck.Files(canonical)
	if err != nil {
		return runmodel.VerifierProfile{}, fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	out.Digest = goalBindDigest(registered, canonical, out.AllowedPaths, profile.ManagedAssertions, profile.ExitOnly, files)
	return out, nil
}

// goalBindDigest 计算目标断言绑定摘要。输入覆盖原登记摘要、规范化断言、允许路径、
// 实际固定验收脚本字节与执行模式；字段带长度前缀，避免拼接歧义。
func goalBindDigest(registered string, assertions []goalcheck.Assertion, allowedPaths []string, managed, exitOnly bool, files map[string][]byte) string {
	spec, err := goalcheck.Spec(assertions)
	if err != nil {
		// 调用方已校验断言；这里只防御性兜底，绝不静默退化成不含断言的摘要。
		spec = "invalid:" + err.Error()
	}
	h := sha256.New()
	writeDigestField(h, "scheme", goalBindScheme)
	writeDigestField(h, "registered", registered)
	writeDigestField(h, "spec", spec)
	writeDigestField(h, "managed", strconv.FormatBool(managed))
	writeDigestField(h, "exit_only", strconv.FormatBool(exitOnly))
	for _, p := range allowedPaths {
		writeDigestField(h, "allow", p)
	}
	names := make([]string, 0, len(files))
	for name := range files {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		writeDigestField(h, "file:"+name, string(files[name]))
	}
	return hex.EncodeToString(h.Sum(nil))
}

func writeDigestField(w io.Writer, name, value string) {
	_, _ = fmt.Fprintf(w, "%s=%d:", name, len(value))
	_, _ = io.WriteString(w, value)
	_, _ = io.WriteString(w, "\n")
}

// BoundGoalAssertionCount 核对运行档位正是由原登记和这组断言绑定生成，再投影计数。
func BoundGoalAssertionCount(profile runmodel.VerifierProfile) (int, error) {
	if len(profile.GoalAssertions) == 0 {
		return 0, nil
	}
	registered := strings.TrimSpace(profile.RegisteredDigest)
	if registered == "" {
		return 0, fmt.Errorf("%w: goal assertions lack a registered verifier digest", ErrTampered)
	}
	actual, err := boundGoalVerifierDigest(registered, profile)
	if err != nil {
		return 0, err
	}
	if actual != profile.Digest {
		return 0, fmt.Errorf("%w: goal assertions differ from the bound verifier", ErrTampered)
	}
	return len(profile.GoalAssertions), nil
}

// boundGoalVerifierDigest 按冻结后的原登记摘要重算绑定摘要；GoalAssertions 必须已通过校验。
func boundGoalVerifierDigest(registered string, profile runmodel.VerifierProfile) (string, error) {
	if len(profile.GoalAssertions) == 0 {
		return "", fmt.Errorf("%w: bound verifier profile has no goal assertions", ErrInvalid)
	}
	files, err := goalcheck.Files(profile.GoalAssertions)
	if err != nil {
		return "", fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	return goalBindDigest(registered, profile.GoalAssertions, profile.AllowedPaths, profile.ManagedAssertions, profile.ExitOnly, files), nil
}

// registeredVerifierProfile 返回只含原登记内容的档位：目标断言与登记摘要字段不参与 ProfileDigest。
// 已绑定目标断言的自动登记（ManagedAssertions 且 GoalAssertions 非空）的 AllowedPaths 已被替代，
// 必须从固定资料恢复原登记允许路径，否则无法重算原登记摘要；未绑定的原版档位保持既有行为。
func registeredVerifierProfile(p runmodel.VerifierProfile) (runmodel.VerifierProfile, error) {
	orig := p
	orig.GoalAssertions = nil
	orig.RegisteredDigest = ""
	if p.ManagedAssertions && len(p.GoalAssertions) > 0 {
		oldPaths, err := managedRegisteredPaths(p)
		if err != nil {
			return runmodel.VerifierProfile{}, err
		}
		orig.AllowedPaths = oldPaths
	}
	return orig, nil
}

// managedRegisteredPaths 从自动登记的固定资料恢复原登记允许路径。
// 兼容两种历史资料：dev.5 旧版只有 check.js 一个文件，当前版本是 check.js 与 export-loader.cjs
// 两个文件；辨认统一走 goalcheck.IdentifyManagedFiles。只读取目录内已有文件，拒绝符号链接、
// 非常规文件、未知文件与越界路径；识别不出固定资料就返回 ErrTampered。
func managedRegisteredPaths(p runmodel.VerifierProfile) ([]string, error) {
	if strings.TrimSpace(p.ReadRoot) == "" {
		return nil, fmt.Errorf("%w: managed verifier has no test tree", ErrTampered)
	}
	root, err := filepath.Abs(p.ReadRoot)
	if err != nil {
		return nil, fmt.Errorf("%w: managed verifier test tree: %v", ErrInvalid, err)
	}
	realRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		return nil, fmt.Errorf("%w: managed verifier test tree: %v", ErrTampered, err)
	}
	entries, err := os.ReadDir(realRoot)
	if err != nil {
		return nil, fmt.Errorf("%w: managed verifier test tree: %v", ErrTampered, err)
	}
	if len(entries) != 1 && len(entries) != 2 {
		return nil, fmt.Errorf("%w: managed verifier test tree must contain exactly one or two fixed files", ErrTampered)
	}
	for _, entry := range entries {
		if !entry.Type().IsRegular() {
			return nil, fmt.Errorf("%w: managed verifier test tree contains a non-regular file", ErrTampered)
		}
		if entry.Name() != goalcheck.CheckFile && entry.Name() != goalcheck.ExportLoaderFile {
			return nil, fmt.Errorf("%w: managed verifier test tree contains unknown file %q", ErrTampered, entry.Name())
		}
	}
	read := func(name string) ([]byte, error) {
		if err := goalcheck.ValidateRelPath(name); err != nil {
			return nil, fmt.Errorf("%w: fixed check file %q", ErrInvalid, name)
		}
		full := filepath.Join(root, filepath.FromSlash(name))
		if !within(root, full) {
			return nil, fmt.Errorf("%w: fixed check file escapes test tree", ErrInvalid)
		}
		fi, err := os.Lstat(full)
		if err != nil {
			return nil, fmt.Errorf("%w: fixed check file %s: %v", ErrTampered, name, err)
		}
		if !fi.Mode().IsRegular() {
			return nil, fmt.Errorf("%w: fixed check file %s is not a regular file", ErrTampered, name)
		}
		if fi.Size() > goalcheck.MaxManagedCheckBytes {
			return nil, fmt.Errorf("%w: fixed check file %s is too large", ErrTampered, name)
		}
		real, err := filepath.EvalSymlinks(full)
		if err != nil {
			return nil, fmt.Errorf("%w: fixed check file %s: %v", ErrTampered, name, err)
		}
		if !within(realRoot, real) {
			return nil, fmt.Errorf("%w: fixed check file %s escapes test tree", ErrTampered, name)
		}
		return os.ReadFile(full)
	}
	files := make(map[string][]byte, len(entries))
	for _, name := range []string{goalcheck.CheckFile, goalcheck.ExportLoaderFile} {
		if _, err := os.Lstat(filepath.Join(root, name)); err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return nil, fmt.Errorf("%w: fixed check file %s: %v", ErrTampered, name, err)
		}
		data, err := read(name)
		if err != nil {
			return nil, err
		}
		files[name] = data
	}
	spec, ok := goalcheck.IdentifyManagedFiles(files)
	if !ok {
		return nil, fmt.Errorf("%w: managed verifier fixed files are not identifiable", ErrTampered)
	}
	assertions, err := goalcheck.ParseManagedSpec(spec)
	if err != nil {
		return nil, fmt.Errorf("%w: managed verifier fixed assertions: %w", ErrTampered, err)
	}
	if len(assertions) == 0 {
		return nil, fmt.Errorf("%w: managed verifier fixed assertions are empty", ErrTampered)
	}
	return goalcheck.AssertionPaths(assertions), nil
}

// writeGoalChecks 把本次断言对应的固定验收脚本写入运行私有目录（<runDir>/goal-checks），
// 目录 0700、文件 0400；不写原工程、不覆盖持久登记。返回实际目录与内容摘要，供冻结复核与报告使用。
func (s *Store) writeGoalChecks(runDir string, assertions []goalcheck.Assertion) (string, string, error) {
	files, err := goalcheck.Files(assertions)
	if err != nil {
		return "", "", fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	dir := filepath.Join(runDir, goalChecksDirName)
	if !within(runDir, dir) {
		return "", "", fmt.Errorf("%w: goal checks dir escapes run dir", ErrInvalid)
	}
	if fi, err := os.Lstat(dir); err == nil {
		if !fi.IsDir() || fi.Mode()&fs.ModeSymlink != 0 {
			return "", "", fmt.Errorf("%w: goal checks dir is not a real directory", ErrTampered)
		}
		if err := os.RemoveAll(dir); err != nil {
			return "", "", err
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return "", "", err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", "", err
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return "", "", err
	}
	names := make([]string, 0, len(files))
	for name := range files {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if err := goalcheck.ValidateRelPath(name); err != nil {
			return "", "", fmt.Errorf("%w: fixed check file %q", ErrInvalid, name)
		}
		full := filepath.Join(dir, filepath.FromSlash(name))
		if !within(dir, full) {
			return "", "", fmt.Errorf("%w: fixed check file escapes goal checks dir", ErrInvalid)
		}
		f, err := os.OpenFile(full, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err != nil {
			return "", "", err
		}
		if _, err := f.Write(files[name]); err != nil {
			f.Close()
			return "", "", err
		}
		if err := f.Close(); err != nil {
			return "", "", err
		}
		if err := os.Chmod(full, 0o400); err != nil {
			return "", "", err
		}
	}
	m, err := s.buildManifest(dir)
	if err != nil {
		return "", "", err
	}
	return dir, m.Digest(), nil
}

// combinedChecksDigest 把本次实际执行的一棵或多棵冻结测试树摘要绑定为一个报告字段。
func combinedChecksDigest(parts ...string) string {
	kept := make([]string, 0, len(parts))
	for _, p := range parts {
		if p != "" {
			kept = append(kept, p)
		}
	}
	switch len(kept) {
	case 0:
		return ""
	case 1:
		return kept[0]
	}
	h := sha256.New()
	for _, p := range kept {
		_, _ = fmt.Fprintf(h, "checks=%s\n", p)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// cloneVerifierProfile 深拷贝档位切片与目标断言，避免绑定结果与原任务记录共享底层数据。
func cloneVerifierProfile(p runmodel.VerifierProfile) runmodel.VerifierProfile {
	cp := p
	cp.Argv = append([]string(nil), p.Argv...)
	cp.AllowedPaths = append([]string(nil), p.AllowedPaths...)
	if len(p.Checks) > 0 {
		checks := make([]runmodel.VerifierCheck, len(p.Checks))
		for i, c := range p.Checks {
			checks[i] = runmodel.VerifierCheck{Name: c.Name, Args: append([]string(nil), c.Args...)}
		}
		cp.Checks = checks
	}
	cp.GoalAssertions = runmodel.CloneGoalAssertions(p.GoalAssertions)
	return cp
}
