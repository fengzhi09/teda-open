package verification

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"teda/internal/runmodel"
)

// ReportCheckSummary is a display record without verifier arguments or output.
type ReportCheckSummary struct {
	Name   string
	Status string
	Kind   string
}

// SummarizeBoundReport projects checks from report bytes whose binding and digest
// have already been checked. Nested output is interpreted only for the fixed host script.
func SummarizeBoundReport(raw []byte, goalAssertionsBound bool) ([]ReportCheckSummary, error) {
	var report report
	if err := json.Unmarshal(raw, &report); err != nil {
		return nil, err
	}
	var out []ReportCheckSummary
	for _, check := range report.Checks {
		status := "failed"
		switch {
		case check.Skipped != "" || check.Truncated || report.Verdict == runmodel.VerdictInconclusive:
			status = "inconclusive"
		case check.OK:
			status = "passed"
		}
		if goalAssertionsBound && check.Name == goalCheckName && slices.Equal(check.Argv, goalCheckArgv()) &&
			check.Skipped == "" && !check.Truncated && report.Verdict != runmodel.VerdictInconclusive {
			if results := summarizeGoalAssertions(check.Stdout, check.OK); len(results) != 0 {
				out = append(out, results...)
				continue
			}
		}
		out = append(out, ReportCheckSummary{Name: check.Name, Kind: "verifier_check", Status: status})
	}
	return out, nil
}

func summarizeGoalAssertions(stdout string, passed bool) []ReportCheckSummary {
	var result struct {
		OK      *bool `json:"ok"`
		Results []struct {
			Name string `json:"name"`
			Kind string `json:"kind"`
			Path string `json:"path"`
			OK   *bool  `json:"ok"`
		} `json:"results"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(stdout)), &result); err != nil ||
		result.OK == nil || *result.OK != passed || len(result.Results) == 0 || len(result.Results) > 64 {
		return nil
	}
	out := make([]ReportCheckSummary, 0, len(result.Results))
	allPassed := true
	for i, row := range result.Results {
		if row.OK == nil {
			return nil
		}
		name := row.Name
		if name == "" || name == row.Kind+":"+row.Path {
			name = fmt.Sprintf("目标断言 %d", i+1)
		}
		status := "failed"
		if *row.OK {
			status = "passed"
		}
		allPassed = allPassed && *row.OK
		out = append(out, ReportCheckSummary{Name: name, Kind: "goal_assertion", Status: status})
	}
	if allPassed != passed {
		return nil
	}
	return out
}
