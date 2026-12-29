package resourceapi

import (
	"fmt"
	"reflect"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type catalogGroup int

const (
	catalogHidden catalogGroup = iota
	catalogResources
	catalogSuites
	catalogConsultations
)

func (r boundRoute) inCatalog(group catalogGroup) boundRoute {
	r.catalog = group
	return r
}

// CatalogDefinitions 按网关登记提取普通身份可见的静态工具定义。
func CatalogDefinitions() (resources, suites, consultations []*mcp.Tool, err error) {
	d := Dispatcher{enableResources: true}
	groups := [...]*[]*mcp.Tool{
		catalogResources:     &resources,
		catalogSuites:        &suites,
		catalogConsultations: &consultations,
	}
	for _, route := range append(d.buildRoutes(), d.crossLayerAskRoutes()...) {
		if route.catalog == catalogHidden {
			continue
		}
		tool, err := route.definition()
		if err != nil {
			return nil, nil, nil, err
		}
		group := groups[route.catalog]
		*group = append(*group, tool)
	}
	return resources, suites, consultations, nil
}

// SuiteHookDefinitions 提取由调用方显式选中的内置工具钩子定义。
func SuiteHookDefinitions(hooks []SuiteToolHook) ([]*mcp.Tool, error) {
	tools := make([]*mcp.Tool, 0, len(hooks))
	for _, hook := range hooks {
		tool, err := hook.definition()
		if err != nil {
			return nil, err
		}
		tools = append(tools, tool)
	}
	return tools, nil
}

func typedToolDefinition[In, Out any](tool *mcp.Tool) (*mcp.Tool, error) {
	definition := *tool
	var err error
	// 使用 mcp.AddTool 所用的推断器，避免为了读取 schema 建立 MCP 会话。
	if definition.InputSchema == nil {
		t := reflect.TypeFor[In]()
		if t == reflect.TypeFor[any]() {
			definition.InputSchema = &jsonschema.Schema{Type: "object"}
		} else {
			definition.InputSchema, err = inferToolSchema(t)
			if err != nil {
				return nil, fmt.Errorf("%s input schema: %w", tool.Name, err)
			}
		}
	}
	if t := reflect.TypeFor[Out](); definition.OutputSchema == nil && t != reflect.TypeFor[any]() {
		definition.OutputSchema, err = inferToolSchema(t)
		if err != nil {
			return nil, fmt.Errorf("%s output schema: %w", tool.Name, err)
		}
	}
	return &definition, nil
}

func inferToolSchema(t reflect.Type) (*jsonschema.Schema, error) {
	if t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	return jsonschema.ForType(t, &jsonschema.ForOptions{})
}
