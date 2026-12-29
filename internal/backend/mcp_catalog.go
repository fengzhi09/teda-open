package backend

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"teda/internal/interactionmcp"
	"teda/internal/knowledge"
	"teda/internal/resourceapi"
	"teda/internal/suitemcp"
	"teda/internal/uiprotocol"
)

var cachedManagerMCPCatalog = sync.OnceValues(buildManagerMCPCatalog)

func managerMCPCatalog(ctx context.Context) ([]uiprotocol.MCPService, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	services, err := cachedManagerMCPCatalog()
	if err != nil {
		return nil, err
	}
	result := slices.Clone(services)
	for i := range result {
		result[i].Tools = slices.Clone(result[i].Tools)
		for j := range result[i].Tools {
			tool := &result[i].Tools[j]
			tool.InputSchema = bytes.Clone(tool.InputSchema)
			tool.OutputSchema = bytes.Clone(tool.OutputSchema)
			if tool.ReadOnly != nil {
				readOnly := *tool.ReadOnly
				tool.ReadOnly = &readOnly
			}
		}
	}
	return result, nil
}

func buildManagerMCPCatalog() ([]uiprotocol.MCPService, error) {
	resources, suiteResources, consultations, err := resourceapi.CatalogDefinitions()
	if err != nil {
		return nil, err
	}
	suiteTools, err := suitemcp.ToolDefinitions()
	if err != nil {
		return nil, err
	}
	interactionTools, err := interactionmcp.ToolDefinitions()
	if err != nil {
		return nil, err
	}
	knowledgeTools, err := knowledge.ToolDefinitions()
	if err != nil {
		return nil, err
	}
	groups := []struct {
		id, name, source string
		tools            []*mcp.Tool
	}{
		{"catalog-resource", "TEDA 系统资源", "静态目录。资源内容依当前目标的范围与固定修订开放。", resources},
		{"catalog-suite", "TEDA 业务套件", "静态目录。套件工具需核对当前目标绑定、修订和授权。", append(suiteResources, suiteTools...)},
		{"catalog-consultation", "TEDA 业务咨询", "静态目录。跨层咨询需受信网关启用并核对咨询双方的授权。", consultations},
		{"catalog-interaction", "TEDA 受控动作", "静态目录。受控动作取决于当前实例的授权与驱动状态。", interactionTools},
		{"catalog-knowledge", "TEDA 知识", "静态目录。知识服务按领取方和当前任务核对访问范围。", knowledgeTools},
	}
	services := make([]uiprotocol.MCPService, 0, len(groups))
	for _, group := range groups {
		byName := make(map[string]uiprotocol.MCPTool, len(group.tools))
		for _, definition := range group.tools {
			if strings.HasPrefix(definition.Name, "teda_admin_") || strings.HasPrefix(definition.Name, "teda_suite_admin_") {
				return nil, fmt.Errorf("unexpected admin tool in public catalog")
			}
			if _, ok := byName[definition.Name]; ok {
				return nil, fmt.Errorf("duplicate tool %s in catalog service %s", definition.Name, group.id)
			}
			tool, err := catalogMCPTool(definition)
			if err != nil {
				return nil, fmt.Errorf("catalog tool %s: %w", definition.Name, err)
			}
			byName[definition.Name] = tool
		}
		service := uiprotocol.MCPService{ID: group.id, Name: group.name, Source: group.source}
		for _, name := range slices.Sorted(maps.Keys(byName)) {
			service.Tools = append(service.Tools, byName[name])
		}
		services = append(services, service)
	}
	body, err := json.Marshal(services)
	if err != nil {
		return nil, err
	}
	if len(body) > MaxPageBytes/2 {
		return nil, fmt.Errorf("MCP catalog exceeds response budget")
	}
	return services, nil
}

func catalogMCPTool(definition *mcp.Tool) (uiprotocol.MCPTool, error) {
	input, err := json.Marshal(definition.InputSchema)
	if err != nil {
		return uiprotocol.MCPTool{}, err
	}
	tool := uiprotocol.MCPTool{
		Name: definition.Name, Title: definition.Title, Description: definition.Description,
		InputSchema: input,
	}
	if definition.OutputSchema != nil {
		tool.OutputSchema, err = json.Marshal(definition.OutputSchema)
		if err != nil {
			return uiprotocol.MCPTool{}, err
		}
	}
	if annotations := definition.Annotations; annotations != nil {
		readOnly := annotations.ReadOnlyHint
		tool.ReadOnly = &readOnly
		if tool.Title == "" {
			tool.Title = annotations.Title
		}
	}
	return tool, nil
}
