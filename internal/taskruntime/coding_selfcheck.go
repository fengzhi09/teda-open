package taskruntime

import (
	"fmt"
	"slices"
	"strings"

	"teda/internal/codingsop"
	"teda/internal/patchtext"
)

// checkCodingCandidateStructure checks the stopped L2 writer's candidate without
// running its code or consuming L3 checks. It does not claim functional self-test evidence.
func checkCodingCandidateStructure(req codingsop.ImplementRequest, candidate map[string]string) codingsop.SelfTestReport {
	const unverified = "功能自测未核实"
	failure := func(err error) codingsop.SelfTestReport {
		return codingsop.SelfTestReport{Summary: "L2 结构检查失败，" + unverified + "。 " + err.Error()}
	}

	changes := patchtext.ChangedPaths(req.Baseline.Files, candidate)
	if len(changes) == 0 {
		return failure(fmt.Errorf("候选文件相对基线没有内容变更"))
	}
	if err := codingsop.ValidateAllowedPaths(changes, req.Grant.AllowedPaths); err != nil {
		return failure(err)
	}

	// Replay only text changes. Existing binary changes remain available for the
	// independent verifier; the text patch format does not reproduce those bytes.
	baseText, candidateText := make(map[string]string), make(map[string]string)
	baseFiles := make(map[string]patchtext.File)
	for _, file := range changes {
		before, hasBefore := req.Baseline.Files[file]
		after, hasAfter := candidate[file]
		if patchtext.IsBinaryBytes([]byte(before)) || patchtext.IsBinaryBytes([]byte(after)) {
			continue
		}
		if hasBefore {
			baseText[file] = before
			baseFiles[file] = patchtext.File{Data: []byte(before)}
		}
		if hasAfter {
			candidateText[file] = after
		}
	}
	patch, textChanges := patchtext.DiffFiles(baseText, candidateText)
	replayed, applied, err := patchtext.ApplyFiles(baseFiles, []byte(patch))
	if err != nil {
		return failure(fmt.Errorf("文本补丁复演失败: %w", err))
	}
	if !slices.Equal(applied, textChanges) || len(replayed) != len(candidateText) {
		return failure(fmt.Errorf("文本补丁复演的文件集合与候选不一致"))
	}
	for _, file := range textChanges {
		f, exists := replayed[file]
		content, expected := candidateText[file]
		if exists != expected || string(f.Data) != content {
			return failure(fmt.Errorf("文本补丁复演结果与候选不一致: %s", file))
		}
	}

	summary := fmt.Sprintf("L2 结构检查通过，变更路径 %d 项均在授权内，文本补丁 %d 项已逐字节复演，二进制内容 %d 项未复演。%s。",
		len(changes), len(textChanges), len(changes)-len(textChanges), unverified)
	evidence := fmt.Sprintf("基线摘要 %s，文本补丁摘要 %s", req.Baseline.Digest, patchtext.Digest([]byte(patch)))
	return codingsop.SelfTestReport{
		Passed:  true,
		Summary: summary + " " + evidence,
		Details: []string{"变更路径 " + strings.Join(changes, "、")},
	}
}
