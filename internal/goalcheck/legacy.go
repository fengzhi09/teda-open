package goalcheck

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
)

const (
	// LegacyCheckScriptSHA256 是 dev.5（提交 8075579）写入应用私有检查目录的固定 check.js 模板
	// （占位行 const SPEC = /*SPEC*/ null;）的 SHA-256。这里只保留摘要用于身份辨认，不保留、
	// 不复制也不执行旧脚本；任何与历史模板不同的字节都不能冒充旧版自动资料。
	LegacyCheckScriptSHA256 = "a4e0d3a75b079bfed559026eabde4c17db2c8a9b1e17d807a4392f9d6bade679"

	// MaxManagedCheckBytes 限制单个固定验收脚本的最大字节数，避免把任意大文件读入后辨认。
	MaxManagedCheckBytes = 8 << 20

	// legacySpecLinePrefix 是旧版脚本中唯一 SPEC 行的固定前缀；旧版写入时把占位 /*SPEC*/ null
	// 单次替换为 JSON 数据，因此生成结果中不再含占位标记。
	legacySpecLinePrefix  = "const SPEC = "
	legacySpecPlaceholder = "const SPEC = /*SPEC*/ null;"
)

// IdentifyManagedFiles 严格辨认一组固定验收资料：新版恰好由 check.js 与 export-loader.cjs 两个文件
// 组成，dev.5 旧版恰好只有 check.js 一个文件。其他任何文件集合、任何字节偏离都返回 false。
// 该函数是 l2config 与 verification 共用的唯一辨认入口，调用方仍需自行校验受管路径、符号链接与
// 目录内文件集合。
func IdentifyManagedFiles(files map[string][]byte) (string, bool) {
	switch len(files) {
	case 1:
		check, ok := files[CheckFile]
		if !ok {
			return "", false
		}
		return IdentifyLegacyCheckFile(check)
	case 2:
		return IdentifyFixedFiles(files)
	default:
		return "", false
	}
}

// IdentifyLegacyCheckFile 严格辨认 dev.5 旧版单文件 check.js：
//   - 大小受控，且生成结果中不得残留 /*SPEC*/ 占位标记；
//   - 脚本中必须恰好有一行以 const SPEC = 开头、以 ; 结尾的原 SPEC 数据行；
//   - 把该行替换回固定占位行后，整份脚本的 SHA-256 必须精确等于已验证的旧版模板摘要；
//   - SPEC 必须可解析为历史断言格式、只含旧版支持的四种断言类型，并能按旧版规范化规则
//     逐字节还原为同一行数据。
//
// 任一条件不满足都返回 false：绝不把自定义脚本或被改动的旧脚本猜测为自动资料，也不执行脚本。
func IdentifyLegacyCheckFile(check []byte) (string, bool) {
	if len(check) == 0 || len(check) > MaxManagedCheckBytes {
		return "", false
	}
	if bytes.Contains(check, []byte("/*SPEC*/")) {
		return "", false
	}
	lines := strings.Split(string(check), "\n")
	specLine := ""
	found := 0
	for i, line := range lines {
		if !strings.HasPrefix(line, legacySpecLinePrefix) {
			continue
		}
		found++
		if found > 1 || !strings.HasSuffix(line, ";") {
			return "", false
		}
		specLine = strings.TrimSuffix(strings.TrimPrefix(line, legacySpecLinePrefix), ";")
		lines[i] = legacySpecPlaceholder
	}
	if found != 1 || specLine == "" || len(specLine) > MaxManagedCheckBytes {
		return "", false
	}
	sum := sha256.Sum256([]byte(strings.Join(lines, "\n")))
	if hex.EncodeToString(sum[:]) != LegacyCheckScriptSHA256 {
		return "", false
	}
	// 数据必须能按历史规则规范化还原为同一行，证明它确实由旧版生成器写出，而非手写等价 JSON。
	if _, err := ParseLegacySpec(specLine); err != nil {
		return "", false
	}
	return specLine, true
}

// ParseManagedSpec 解析 IdentifyManagedFiles 返回的 SPEC 数据并校验断言合法。
// 只接受恰好一个 assertions 字段，拒绝未知字段与尾随数据。
func ParseManagedSpec(spec string) ([]Assertion, error) {
	var parsed struct {
		Assertions []Assertion `json:"assertions"`
	}
	dec := json.NewDecoder(strings.NewReader(spec))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&parsed); err != nil {
		return nil, fmt.Errorf("%w: 固定资料 SPEC 不可解析: %v", ErrAssertion, err)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("%w: 固定资料 SPEC 含尾随数据", ErrAssertion)
	}
	if err := ValidateAssertions(parsed.Assertions); err != nil {
		return nil, err
	}
	return parsed.Assertions, nil
}

// ParseLegacySpec 在 ParseManagedSpec 之上追加旧版格式约束：至少一条断言、只允许旧版脚本支持的
// 四种断言类型，且规范化后必须逐字节等于输入的 SPEC 行。
func ParseLegacySpec(spec string) ([]Assertion, error) {
	assertions, err := ParseManagedSpec(spec)
	if err != nil {
		return nil, err
	}
	if len(assertions) == 0 {
		return nil, fmt.Errorf("%w: 旧版固定资料没有断言", ErrAssertion)
	}
	for _, a := range assertions {
		switch a.Kind {
		case KindFileContains, KindFileNotContains, KindJSONEquals, KindFileRefs:
		default:
			return nil, fmt.Errorf("%w: 旧版固定资料不支持断言类型 %q", ErrAssertion, a.Kind)
		}
	}
	restored, err := Spec(assertions)
	if err != nil {
		return nil, err
	}
	if restored != spec {
		return nil, fmt.Errorf("%w: 旧版固定资料不是规范化的历史格式", ErrAssertion)
	}
	return assertions, nil
}
