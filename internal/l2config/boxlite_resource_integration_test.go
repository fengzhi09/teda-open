package l2config

import (
	"context"
	"strings"

	"teda/internal/runmodel"
)

type resourceFixtureObserver struct {
	boxLiteTestObserver
	spec runmodel.RunSpec
}

func (o *resourceFixtureObserver) CheckRunGrant(ctx context.Context, spec runmodel.RunSpec) error {
	if spec.Task != o.spec.Task || spec.Run != o.spec.Run || spec.GrantEpoch != o.spec.GrantEpoch || spec.Command != o.spec.Command {
		return runmodel.ErrInvalid
	}
	return ctx.Err()
}

type fixtureTool struct {
	Name     string        `json:"name"`
	Type     string        `json:"type"`
	Tools    []fixtureTool `json:"tools"`
	Function *fixtureTool  `json:"function"`
}

func findFixtureTool(tools []fixtureTool, name, namespace string) (string, string) {
	for _, tool := range tools {
		if tool.Type == "namespace" {
			if found, ns := findFixtureTool(tool.Tools, name, tool.Name); found != "" {
				return found, ns
			}
		}
		if tool.Function != nil {
			tool = *tool.Function
		}
		if strings.HasSuffix(tool.Name, name) {
			return tool.Name, namespace
		}
	}
	return "", ""
}
