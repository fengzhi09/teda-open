package datadisplay

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const Help = "先调用 teda_data_display_describe 查询模板和字段，再调用 teda_data_display_query 提供数据或读取当前授权的资源目录。展示只供阅读。"

// DescribeDescriptor describes the data display help tool.
func DescribeDescriptor() *mcp.Tool {
	openWorld := false
	return &mcp.Tool{
		Name: DescribeTool, Title: "查看数据展示用法", Description: Help,
		InputSchema: object(nil), Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: &openWorld},
	}
}

type templateDescription struct {
	Name        string `json:"name"`
	Title       string `json:"title"`
	Columns     string `json:"columns"`
	Usage       string `json:"usage"`
	ResourceURI string `json:"resource_uri,omitempty"`
}

// Describe documents the template registry and query constraints for the current service.
func Describe(raw json.RawMessage, dynamicSource string, resourcesEnabled bool) (*mcp.CallToolResult, error) {
	if len(bytes.TrimSpace(raw)) != 0 {
		var args struct{}
		if err := decode(raw, object(nil), &args); err != nil {
			return nil, err
		}
	}
	templates := make([]templateDescription, 0, len(layouts))
	for _, l := range layouts {
		item := templateDescription{Name: l.name, Title: l.title, Usage: l.usage, Columns: "两列，依次为 text 和 number"}
		if l.name == "table" {
			item.Columns = "1 至 12 列，支持 text 和 number"
		}
		if resourcesEnabled {
			item.ResourceURI = l.uri()
		}
		templates = append(templates, item)
	}

	sources := map[string]string{SourceInline: "使用当前消息声明的数据。填写 data。"}
	examples := []json.RawMessage{
		json.RawMessage(`{"version":1,"template":"bar","source":"inline","data":{"title":"可用库存","source_label":"本轮库存记录","columns":[{"label":"颜色","type":"text"},{"label":"件数","type":"number","unit":"件"}],"rows":[["白色",0],["红色",12],["蓝色",null]]}}`),
	}
	switch dynamicSource {
	case SourceCatalog:
		sources[SourceCatalog] = "查询当前授权的资源目录元数据。用 table 模板并省略 data。"
		examples = append(examples, json.RawMessage(`{"version":1,"template":"table","source":"resource_catalog"}`))
	case SourceProgress:
		sources[SourceProgress] = "由网页宿主查询当前工程的状态计数。用 table 或 bar 模板并省略 data。"
		examples = append(examples, json.RawMessage(`{"version":1,"template":"bar","source":"project_progress"}`))
	}
	var help strings.Builder
	help.WriteString("填写 version=1、template 和 source。")
	for _, template := range templates {
		fmt.Fprintf(&help, "\n%s %s。%s。%s", template.Name, template.Title, template.Columns, template.Usage)
	}
	fmt.Fprintf(&help, "\ndata 包含 title、columns 和 rows，可补充 summary、source_label 和 as_of。列填写 label 和 type，可补充 unit 和 description。0 是实测或已知的数值。null 表示缺失或未知。最多 %d 行，UTF-8 JSON 上限为 %d KiB。", MaxRows, MaxBytes/1024)
	for _, source := range []string{SourceInline, dynamicSource} {
		if usage, ok := sources[source]; ok {
			fmt.Fprintf(&help, "\n%s %s", source, usage)
		}
	}
	fmt.Fprintf(&help, "\n内联示例 %s", examples[0])
	text := help.String()
	return &mcp.CallToolResult{
		Content: []mcp.Content{&mcp.TextContent{Text: text}},
		StructuredContent: map[string]any{
			"version": Version, "templates": templates, "sources": sources,
			"max_bytes": MaxBytes, "max_rows": MaxRows, "query_schema": querySchema(dynamicSource, false),
			"examples": examples, "help": text,
		},
	}, nil
}
