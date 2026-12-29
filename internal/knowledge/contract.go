package knowledge

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"sync"

	"github.com/google/jsonschema-go/jsonschema"
)

// contractSchemas 把嵌入的工具定义解析成可校验实例的已解析 Schema，HTTP 入口与 MCP 入口共用同一份合同。
type contractSchemas struct {
	once    sync.Once
	input   map[string]*jsonschema.Resolved
	output  map[string]*jsonschema.Resolved
	loadErr error
}

var contracts contractSchemas

func (c *contractSchemas) load() {
	c.once.Do(func() {
		var doc struct {
			Tools []struct {
				Name         string          `json:"name"`
				InputSchema  json.RawMessage `json:"inputSchema"`
				OutputSchema json.RawMessage `json:"outputSchema"`
			} `json:"tools"`
		}
		if err := json.Unmarshal(toolsJSON, &doc); err != nil {
			c.loadErr = err
			return
		}
		c.input = map[string]*jsonschema.Resolved{}
		c.output = map[string]*jsonschema.Resolved{}
		for _, tool := range doc.Tools {
			input, err := resolveSchema(tool.InputSchema)
			if err != nil {
				c.loadErr = fmt.Errorf("工具 %s 的输入合同不可用：%w", tool.Name, err)
				return
			}
			output, err := resolveSchema(tool.OutputSchema)
			if err != nil {
				c.loadErr = fmt.Errorf("工具 %s 的输出合同不可用：%w", tool.Name, err)
				return
			}
			c.input[tool.Name] = input
			c.output[tool.Name] = output
		}
	})
}

func resolveSchema(raw json.RawMessage) (*jsonschema.Resolved, error) {
	if len(raw) == 0 {
		return nil, errors.New("缺少 schema")
	}
	var schema jsonschema.Schema
	if err := json.Unmarshal(raw, &schema); err != nil {
		return nil, err
	}
	return schema.Resolve(nil)
}

// contractInstance 把原文解码成校验器可精确判定的实例，整数保留为整型而非浮点或数字字符串。
func contractInstance(raw []byte) (any, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var instance any
	if err := dec.Decode(&instance); err != nil {
		return nil, err
	}
	return normalizeNumbers(instance), nil
}

func normalizeNumbers(value any) any {
	switch typed := value.(type) {
	case map[string]any:
		for key, item := range typed {
			typed[key] = normalizeNumbers(item)
		}
		return typed
	case []any:
		for i, item := range typed {
			typed[i] = normalizeNumbers(item)
		}
		return typed
	case json.Number:
		if n, err := typed.Int64(); err == nil {
			return n
		}
		if f, err := typed.Float64(); err == nil {
			return f
		}
		return typed.String()
	default:
		return value
	}
}

// ValidateInput 按工具输入合同校验原始 JSON，null、数组元素与长度约束与 MCP 入口完全一致。
func ValidateInput(tool string, raw []byte) error {
	return validateContract(tool, raw, true)
}

// ValidateOutput 按工具输出合同校验已序列化的结果，目录内容也必须落在领域约束之内。
func ValidateOutput(tool string, raw []byte) error {
	return validateContract(tool, raw, false)
}

func validateContract(tool string, raw []byte, input bool) error {
	contracts.load()
	if contracts.loadErr != nil {
		return contracts.loadErr
	}
	kind, resolved := "输出", contracts.output[tool]
	if input {
		kind, resolved = "输入", contracts.input[tool]
	}
	if resolved == nil {
		return errors.New("没有工具 " + tool + " 的" + kind + "合同")
	}
	instance, err := contractInstance(raw)
	if err != nil {
		return err
	}
	return resolved.Validate(&instance)
}
