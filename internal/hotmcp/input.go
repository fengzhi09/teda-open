package hotmcp

import (
	"bytes"
	"encoding/json"
	"slices"

	"teda/internal/uiprotocol"
)

// 自动放行只接受封闭对象及有限枚举参数，不能从模型带入任意命令、路径或查询文本。
type input struct {
	Type                 string               `json:"type"`
	Properties           map[string]parameter `json:"properties"`
	AdditionalProperties *bool                `json:"additionalProperties"`
	Required             []string             `json:"required"`
}
type parameter struct {
	Type string   `json:"type"`
	Enum []string `json:"enum"`
}

func schemaOK(raw json.RawMessage) bool {
	var shape input
	if len(raw) > 4096 || uiprotocol.DecodeStrict(raw, &shape) != nil || shape.Type != "object" ||
		shape.AdditionalProperties == nil || *shape.AdditionalProperties || len(shape.Properties) > 8 {
		return false
	}
	for name, field := range shape.Properties {
		if !namePattern.MatchString(name) || unsafeName.MatchString(name) || !safeText(name, 64) || field.Type != "string" || len(field.Enum) == 0 || len(field.Enum) > 32 {
			return false
		}
		for _, entry := range field.Enum {
			if !safeText(entry, 96) {
				return false
			}
		}
	}
	for _, name := range shape.Required {
		if _, ok := shape.Properties[name]; !ok {
			return false
		}
	}
	return true
}

func validatedArgs(schema, raw json.RawMessage) (map[string]string, bool) {
	var shape input
	if len(raw) > 2048 || json.Unmarshal(schema, &shape) != nil || !json.Valid(raw) {
		return nil, false
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	if t, err := dec.Token(); err != nil || t != json.Delim('{') {
		return nil, false
	}
	out := map[string]string{}
	for dec.More() {
		key, err := dec.Token()
		if err != nil {
			return nil, false
		}
		name, ok := key.(string)
		if _, dup := out[name]; !ok || dup {
			return nil, false
		}
		v, err := dec.Token()
		text, ok := v.(string)
		if err != nil || !ok || !slices.Contains(shape.Properties[name].Enum, text) {
			return nil, false
		}
		out[name] = text
	}
	for _, name := range shape.Required {
		if _, ok := out[name]; !ok {
			return nil, false
		}
	}
	return out, true
}
