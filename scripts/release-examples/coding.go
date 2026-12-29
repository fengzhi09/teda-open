package main

import (
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"teda/internal/goalcheck"
)

//go:embed lap.js
var lapSource string

type lapEvent struct {
	Kind string `json:"kind"`
	AtMS int    `json:"atMs"`
}

type lapResult struct {
	Laps    int `json:"laps"`
	Seconds int `json:"seconds"`
}

type lapCheck struct {
	Name     string     `json:"name"`
	Trace    []lapEvent `json:"trace"`
	Expected lapResult  `json:"expected"`
	Actual   lapResult  `json:"actual"`
}

type codingExample struct {
	Story    storyRef   `json:"story"`
	Input    string     `json:"input"`
	Checks   []lapCheck `json:"checks"`
	Filename string     `json:"filename"`
	Code     string     `json:"code"`
}

// The exported verifier runs the same assertions and loader as the managed
// verifier. This host invocation accepts only the embedded release fixture.
const checkLap = `
const path = require('node:path');
const check = require(path.resolve('checks/check.js'));
const root = path.resolve('candidate');
const report = check(root, check.SPEC);
if (!report.ok) {
  console.error(JSON.stringify(report));
  process.exit(1);
}
const { lap } = require(path.join(root, 'lap.js'));
console.log(JSON.stringify(check.SPEC.assertions.map(({ value }) => lap(...value.args))));
`

func runCoding(ctx context.Context) (codingExample, error) {
	story := storyRef{Path: codingStory, Case: "G10"}
	body, err := readStory(story.Path, story.Case)
	if err != nil {
		return codingExample{}, err
	}
	_, quoted, ok := strings.Cut(body, "\n> ")
	if !ok {
		return codingExample{}, fmt.Errorf("%s 缺少用户原话", story.Case)
	}
	input, _, _ := strings.Cut(quoted, "\n")
	checks := []lapCheck{
		{Name: "完整轨迹", Trace: []lapEvent{{"start", 0}, {"checkpoint-1", 4100}, {"checkpoint-2", 8900}, {"forward", 12400}}, Expected: lapResult{1, 12}},
		{Name: "漏过检查点", Trace: []lapEvent{{"start", 0}, {"checkpoint-1", 4100}, {"forward", 12400}}, Expected: lapResult{0, 12}},
		{Name: "逆向过线", Trace: []lapEvent{{"start", 0}, {"checkpoint-1", 4100}, {"checkpoint-2", 8900}, {"reverse", 12400}}, Expected: lapResult{0, 12}},
	}
	const filename = "lap.js"
	assertions := make([]goalcheck.Assertion, 0, len(checks))
	for _, check := range checks {
		value, err := json.Marshal(struct {
			Args     [1][]lapEvent `json:"args"`
			Expected lapResult     `json:"expected"`
		}{[1][]lapEvent{check.Trace}, check.Expected})
		if err != nil {
			return codingExample{}, err
		}
		assertions = append(assertions, goalcheck.Assertion{
			Kind: goalcheck.KindJSExportEquals, Name: check.Name, Path: filename, Text: "lap", Value: value,
		})
	}
	files, err := goalcheck.Files(assertions)
	if err != nil {
		return codingExample{}, err
	}
	dir, err := os.MkdirTemp("", "teda-release-lap-")
	if err != nil {
		return codingExample{}, err
	}
	defer os.RemoveAll(dir)
	for _, name := range []string{"checks", "candidate"} {
		if err := os.Mkdir(filepath.Join(dir, name), 0700); err != nil {
			return codingExample{}, err
		}
	}
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(dir, "checks", name), content, 0400); err != nil {
			return codingExample{}, err
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "candidate", filename), []byte(lapSource), 0400); err != nil {
		return codingExample{}, err
	}
	node := exec.CommandContext(ctx, "node", "-e", checkLap)
	node.Dir = dir
	for _, variable := range node.Environ() {
		key, _, _ := strings.Cut(variable, "=")
		switch strings.ToUpper(key) {
		case "PATH", "HOME", "SYSTEMROOT":
			node.Env = append(node.Env, variable)
		}
	}
	output, err := node.CombinedOutput()
	if err != nil {
		return codingExample{}, fmt.Errorf("运行目标验收器: %w\n%s", err, output)
	}
	var results []lapResult
	if err := json.Unmarshal(output, &results); err != nil {
		return codingExample{}, err
	}
	if len(results) != len(checks) {
		return codingExample{}, fmt.Errorf("验收器返回 %d 条结果，预期 %d 条", len(results), len(checks))
	}
	for i := range checks {
		if results[i] != checks[i].Expected {
			return codingExample{}, fmt.Errorf("%s 实测 %+v，预期 %+v", checks[i].Name, results[i], checks[i].Expected)
		}
		checks[i].Actual = results[i]
	}
	return codingExample{Story: story, Input: strings.TrimSpace(input), Checks: checks, Filename: filename, Code: lapSource}, nil
}
