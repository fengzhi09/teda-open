package resourceapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"teda/internal/datadisplay"
)

const (
	FuncDataDisplayDescribe = "data_display.describe"
	FuncDataDisplayQuery    = "data_display.query"
)

func (d *Dispatcher) dataDisplayRoutes() []boundRoute {
	source := datadisplay.SourceCatalog
	describe := func(_ context.Context, _ *mcp.CallToolRequest, _ Binding, raw json.RawMessage) (*mcp.CallToolResult, error) {
		return datadisplay.Describe(raw, source, d.enableResources)
	}
	query := func(ctx context.Context, req *mcp.CallToolRequest, binding Binding, raw json.RawMessage) (*mcp.CallToolResult, error) {
		result, err := datadisplay.Query(ctx, raw, source, func(ctx context.Context) (*datadisplay.Dataset, error) {
			return d.displayResourceCatalog(ctx, binding)
		})
		if err != nil {
			return nil, err
		}
		return datadisplay.FormatQuery(req, result, d.enableResources && req != nil), nil
	}
	return []boundRoute{
		bindDataDisplay(FuncDataDisplayDescribe, datadisplay.DescribeDescriptor(), describe).inCatalog(catalogResources),
		bindDataDisplay(FuncDataDisplayQuery, datadisplay.QueryDescriptor(source), query).inCatalog(catalogResources),
	}
}

func bindDataDisplay(name string, tool *mcp.Tool, call func(context.Context, *mcp.CallToolRequest, Binding, json.RawMessage) (*mcp.CallToolResult, error)) boundRoute {
	return boundRoute{
		funcName:   name,
		tool:       tool,
		definition: func() (*mcp.Tool, error) { return tool, nil },
		invoke: func(ctx context.Context, binding Binding, raw json.RawMessage) (any, error) {
			result, err := call(ctx, nil, binding, raw)
			if err != nil {
				return nil, dataDisplayProblem(err)
			}
			return result.StructuredContent, nil
		},
		registerMCP: func(server *mcp.Server, _ *hintDeduper) {
			server.AddTool(tool, func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				ra, ok := authFromContext(ctx)
				if !ok {
					return toolProblemResult(NewProblem("AccessDenied", "缺少受信身份。")), nil
				}
				result, err := call(ctx, req, ra.binding, req.Params.Arguments)
				if err != nil {
					return toolProblemResult(dataDisplayProblem(err)), nil
				}
				return result, nil
			})
		},
	}
}

func dataDisplayProblem(err error) error {
	switch {
	case errors.Is(err, datadisplay.ErrInvalid):
		return NewProblem("InvalidQuery", err.Error())
	case errors.Is(err, datadisplay.ErrUnavailable):
		return NewProblem("DependencyUnavailable", err.Error())
	default:
		return err
	}
}

func (d *Dispatcher) displayResourceCatalog(ctx context.Context, binding Binding) (*datadisplay.Dataset, error) {
	const rowBudget = datadisplay.MaxBytes - 2*1024
	results, err := d.Search(ctx, binding, SearchInput{Limit: datadisplay.MaxRows + 1})
	if err != nil {
		return nil, err
	}
	data := &datadisplay.Dataset{
		Title: "可访问资源目录", SourceLabel: "当前授权的资源目录", AsOf: time.Now().UTC().Format(time.RFC3339),
		Columns: []datadisplay.Column{
			{Label: "来源", Type: "text"},
			{Label: "资源包", Type: "text"},
			{Label: "修订", Type: "number"},
			{Label: "标题", Type: "text"},
		},
		Rows: make([][]any, 0, min(len(results.Items), datadisplay.MaxRows)),
	}
	var used int
	for _, entry := range results.Items {
		title := []rune(entry.Title)
		if len(title) > 256 {
			title = title[:256]
			title[255] = '…'
		}
		row := []any{entry.Ref.Source, entry.Ref.PackageID, entry.Ref.Revision, string(title)}
		wire, err := json.Marshal(row)
		if err != nil {
			return nil, datadisplay.ErrUnavailable
		}
		used += len(wire) + 1
		if len(data.Rows) == datadisplay.MaxRows || used > rowBudget {
			break
		}
		data.Rows = append(data.Rows, row)
	}
	data.Summary = fmt.Sprintf("显示当前授权范围内的 %d 条资源目录记录。", len(data.Rows))
	if len(data.Rows) < len(results.Items) {
		data.Summary += "已达到行数或字节上限。"
	}
	return data, nil
}

func dataDisplayResourceURI(uri string) bool {
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(uri)), "a2ui:")
}
