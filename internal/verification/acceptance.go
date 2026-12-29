package verification

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"

	"teda/internal/runmodel"
)

// evaluateSteerAssertions 在已冻结的候选目录 candDir 上逐条求值声明式补充验收断言。
// 只读取普通文件，逐段检查拒绝符号链接，不执行候选内任何代码。
func evaluateSteerAssertions(candDir string, maxFileBytes int64, sa *runmodel.SteerAcceptanceSpec) ([]checkResult, string, error) {
	if sa == nil {
		return nil, "", nil
	}
	if err := runmodel.ValidateSteerAcceptanceSpec(sa); err != nil {
		return nil, "", err
	}
	if maxFileBytes <= 0 {
		maxFileBytes = 4 << 20
	}
	results := make([]checkResult, 0, len(sa.Assertions))
	firstFail := ""
	for i, a := range sa.Assertions {
		label := strings.TrimSpace(a.Name)
		if label == "" {
			label = fmt.Sprintf("%s:%s", a.Kind, a.Path)
		}
		name := fmt.Sprintf("steer:%d:%s", i+1, label)
		ok, reason := evaluateOneAssertion(candDir, maxFileBytes, a)
		res := checkResult{
			Name:     name,
			OK:       ok,
			ExitCode: 0,
			Reason:   reason,
		}
		if !ok {
			res.ExitCode = 1
			if firstFail == "" {
				firstFail = fmt.Sprintf("steer assertion %s failed: %s", name, reason)
			}
		}
		results = append(results, res)
	}
	return results, firstFail, nil
}

func evaluateOneAssertion(candDir string, maxFileBytes int64, a runmodel.AcceptanceAssertion) (bool, string) {
	switch a.Kind {
	case runmodel.AssertFileContains:
		data, err := readFrozenRegularFile(candDir, a.Path, maxFileBytes)
		if err != nil {
			return false, err.Error()
		}
		if !strings.Contains(string(data), a.Text) {
			return false, fmt.Sprintf("file %s does not contain required text", a.Path)
		}
		return true, ""
	case runmodel.AssertFileNotContains:
		data, err := readFrozenRegularFile(candDir, a.Path, maxFileBytes)
		if err != nil {
			return false, err.Error()
		}
		if strings.Contains(string(data), a.Text) {
			return false, fmt.Sprintf("file %s contains forbidden text", a.Path)
		}
		return true, ""
	case runmodel.AssertJSONEquals:
		data, err := readFrozenRegularFile(candDir, a.Path, maxFileBytes)
		if err != nil {
			return false, err.Error()
		}
		var doc any
		if err := json.Unmarshal(data, &doc); err != nil {
			return false, fmt.Sprintf("file %s is not valid JSON", a.Path)
		}
		actual, ok := walkJSONPath(doc, a.JSONPath)
		if !ok {
			return false, fmt.Sprintf("json_path %s not found in %s", strings.Join(a.JSONPath, "."), a.Path)
		}
		var expected any
		if err := json.Unmarshal(a.Value, &expected); err != nil {
			return false, "invalid expected json value"
		}
		if !reflect.DeepEqual(actual, expected) {
			return false, fmt.Sprintf("json_path %s value mismatch in %s", strings.Join(a.JSONPath, "."), a.Path)
		}
		return true, ""
	case runmodel.AssertFileRefs:
		data, err := readFrozenRegularFile(candDir, a.Path, maxFileBytes)
		if err != nil {
			return false, err.Error()
		}
		var doc any
		if err := json.Unmarshal(data, &doc); err != nil {
			return false, fmt.Sprintf("file %s is not valid JSON", a.Path)
		}
		val, ok := walkJSONPath(doc, a.JSONPath)
		if !ok {
			return false, fmt.Sprintf("json_path %s not found in %s", strings.Join(a.JSONPath, "."), a.Path)
		}
		arr, ok := val.([]any)
		if !ok || len(arr) == 0 {
			return false, fmt.Sprintf("json_path %s in %s must be a non-empty array", strings.Join(a.JSONPath, "."), a.Path)
		}
		for idx, item := range arr {
			rel, ok := item.(string)
			if !ok {
				return false, fmt.Sprintf("file_refs[%d] in %s is not a string", idx, a.Path)
			}
			if _, err := statFrozenRegularFile(candDir, rel); err != nil {
				return false, fmt.Sprintf("file_refs[%d] (%s): %v", idx, rel, err)
			}
		}
		return true, ""
	default:
		return false, fmt.Sprintf("unsupported assertion kind %q", a.Kind)
	}
}

func walkJSONPath(v any, keys []string) (any, bool) {
	cur := v
	for _, k := range keys {
		m, ok := cur.(map[string]any)
		if !ok {
			return nil, false
		}
		next, exists := m[k]
		if !exists {
			return nil, false
		}
		cur = next
	}
	return cur, true
}

func statFrozenRegularFile(candDir, rel string) (string, error) {
	if err := runmodel.ValidateAcceptanceRelPath(rel); err != nil {
		return "", fmt.Errorf("invalid relative path %q", rel)
	}
	cur := candDir
	segs := strings.Split(rel, "/")
	for i, seg := range segs {
		cur = filepath.Join(cur, seg)
		fi, err := os.Lstat(cur)
		if err != nil {
			return "", fmt.Errorf("missing file %s", rel)
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			return "", fmt.Errorf("symlink rejected at %s", rel)
		}
		if i < len(segs)-1 {
			if !fi.IsDir() {
				return "", fmt.Errorf("non-directory component in %s", rel)
			}
		} else {
			if !fi.Mode().IsRegular() {
				return "", fmt.Errorf("non-regular file %s", rel)
			}
		}
	}
	return cur, nil
}

func readFrozenRegularFile(candDir, rel string, maxBytes int64) ([]byte, error) {
	full, err := statFrozenRegularFile(candDir, rel)
	if err != nil {
		return nil, err
	}
	f, err := os.Open(full)
	if err != nil {
		return nil, fmt.Errorf("cannot open %s", rel)
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, fmt.Errorf("cannot read %s", rel)
	}
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("file %s exceeds size limit", rel)
	}
	return data, nil
}
