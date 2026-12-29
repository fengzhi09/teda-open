package experience

import (
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"os"
	"path/filepath"
	"strings"

	"teda/internal/filelock"
	"teda/internal/knowledge"
)

const privateFileLimit = 128 << 10

type CandidateFiles struct {
	Proposal    string `json:"proposal_file"`
	Skill       string `json:"skill_file"`
	Digest      string `json:"proposal_digest"`
	Review      string `json:"review_status"`
	WatchSource string `json:"watch_source,omitempty"`
}

func SavePrivateCandidate(dir string, proposal Proposal, ev Evidence) (CandidateFiles, error) {
	if err := proposal.validate(ev); err != nil {
		return CandidateFiles{}, err
	}
	work, err := os.MkdirTemp(filepath.Dir(dir), ".experience-")
	if err != nil {
		return CandidateFiles{}, err
	}
	defer os.RemoveAll(work)
	for name, data := range map[string]any{"proposal.json": proposal, "source.json": ev} {
		raw, err := json.MarshalIndent(data, "", "  ")
		if err != nil {
			return CandidateFiles{}, err
		}
		if err := writePrivate(filepath.Join(work, name), raw); err != nil {
			return CandidateFiles{}, err
		}
	}
	if err := writePrivate(filepath.Join(work, "SKILL.md"), renderSkill(proposal)); err != nil {
		return CandidateFiles{}, err
	}
	if err := filelock.SyncDir(work); err != nil {
		return CandidateFiles{}, err
	}
	if err := os.Rename(work, dir); err != nil {
		return CandidateFiles{}, err
	}
	if err := filelock.SyncDir(filepath.Dir(dir)); err != nil {
		return CandidateFiles{}, err
	}
	return candidateFiles(dir, proposal), nil
}

func ReadPrivateCandidate(dir, sourceDigest string) (CandidateFiles, error) {
	info, err := os.Lstat(dir)
	if err != nil {
		return CandidateFiles{}, err
	}
	if !info.IsDir() || info.Mode().Perm()&0o077 != 0 {
		return CandidateFiles{}, errors.New("经验候选目录必须为私有目录")
	}
	var ev Evidence
	var proposal Proposal
	for name, output := range map[string]any{"proposal.json": &proposal, "source.json": &ev} {
		raw, err := readPrivate(filepath.Join(dir, name))
		if err != nil || knowledge.StrictDecode(raw, output) != nil {
			return CandidateFiles{}, errors.New("无法核对私有经验文件")
		}
	}
	raw, err := readPrivate(filepath.Join(dir, "SKILL.md"))
	if err != nil || sourceDigest != ev.Digest() || proposal.validate(ev) != nil || string(raw) != string(renderSkill(proposal)) {
		return CandidateFiles{}, errors.New("经验来源、候选摘要或 Skill 文件不符")
	}
	return candidateFiles(dir, proposal), nil
}

func candidateFiles(dir string, p Proposal) CandidateFiles {
	return CandidateFiles{
		Proposal: filepath.Join(dir, "proposal.json"), Skill: filepath.Join(dir, "SKILL.md"),
		Digest: p.Digest(), Review: "pending", WatchSource: p.WatchSource,
	}
}

func renderSkill(p Proposal) []byte {
	conditions, _ := json.MarshalIndent(p.Technique.Conditions, "", "  ")
	quote := func(value string) string {
		return "> " + strings.ReplaceAll(html.EscapeString(value), "\n", "\n> ")
	}
	name := "experience-" + strings.TrimPrefix(p.Digest(), "sha256:")[:16]
	return []byte(fmt.Sprintf(`---
name: %s
description: 源任务提炼的私有做法候选，供独立验收与人工审核。
---

# Skill 候选

待独立正反例和人工审核。来源、修订及证据见同目录的 proposal.json 与 source.json。

%s

## 适用与排除条件

%sjson
%s
%s

## 方法

%s

## 反例

%s
`, name, quote(p.Technique.Title), "```", conditions, "```", quote(p.Technique.Method), quote(p.Technique.Counterexample)))
}

func writePrivate(path string, data []byte) error {
	if len(data) > privateFileLimit {
		return errors.New("私有经验文件超过限额")
	}
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, err = file.Write(data)
	return errors.Join(err, file.Sync(), file.Close())
}

func readPrivate(path string) ([]byte, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0o077 != 0 || info.Size() > privateFileLimit {
		return nil, errors.New("经验候选不是有界私有文件")
	}
	return os.ReadFile(path)
}
